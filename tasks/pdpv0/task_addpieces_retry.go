package pdpv0

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	pdputil "github.com/filecoin-project/curio/pdp"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/tasks/message"
)

// maxAddPiecesRetryPasses is how many scans one follow-up runs before it stops.
// Backoff waits between those scans. A later startup or add failure can start another follow-up.
const maxAddPiecesRetryPasses = 5

// AddPiecesRetryTask retries addPieces after revert, reorg, or marked-lost outcomes
// using the intent and piece_adds rows recorded before the original send.
type AddPiecesRetryTask struct {
	db        *harmonydb.DB
	ethClient ethchain.EthClient
	sender    *message.SenderETH

	baseCtx context.Context

	// mu guards scheduled and pending. scheduled stays set from the first Kick
	// until follow returns, including the time before that goroutine runs.
	mu        sync.Mutex
	scheduled bool
	pending   bool
}

var addRetry atomic.Pointer[AddPiecesRetryTask]

func NewAddPiecesRetryTask(db *harmonydb.DB, ethClient ethchain.EthClient, sender *message.SenderETH) *AddPiecesRetryTask {
	return &AddPiecesRetryTask{db: db, ethClient: ethClient, sender: sender}
}

// Start keeps this task for later kicks, runs one recovery scan, and registers the failure callbacks.
// Call once, after the database and ETH sender exist. ctx is cancelled on process shutdown.
func (t *AddPiecesRetryTask) Start(ctx context.Context) {
	t.baseCtx = ctx
	addRetry.Store(t)
	message.RegisterEthTxFailed(func(context.Context) { t.Kick() })
	message.RegisterEthTxNonceLost(t.onEthTxNonceLost)
	pdputil.RegisterAddPiecesFailed(func(context.Context) { t.Kick() })
	t.Kick()
}

// onEthTxNonceLost schedules an addPieces retry when MessageWatcherEth saw the old
// nonce spent after a shallow reorg. Only pdp-addpieces uses stored extra_data for a
// new-nonce resend while the client session can still be valid.
func (t *AddPiecesRetryTask) onEthTxNonceLost(ctx context.Context, waitHash, sendReason string) {
	if sendReason != reasonPDPAddPieces {
		return
	}
	_, err := t.db.Exec(ctx, `
		UPDATE pdp_piece_add_intents
		SET next_retry_at = CURRENT_TIMESTAMP
		WHERE LOWER(TRIM(BOTH FROM signed_hash)) = LOWER(TRIM(BOTH FROM $1))
		  AND terminal = FALSE
	`, waitHash)
	if err != nil {
		log.Errorw("scheduling addPieces retry after eth nonce lost", "wait_hash", waitHash, "error", err)
		return
	}
	t.Kick()
}

// Kick starts one follow-up, or marks it pending when one is already running or scheduled.
// A string of failures before that goroutine runs does not start another.
// The caller has already recorded the failed add, or this is process startup.
func (t *AddPiecesRetryTask) Kick() {
	if !t.arm() {
		return
	}
	ctx := t.baseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	go t.follow(ctx)
}

// arm records one kick. start is true only when the caller must launch the follow-up goroutine.
func (t *AddPiecesRetryTask) arm() (start bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending = true
	if t.scheduled {
		return false
	}
	t.scheduled = true
	return true
}

// kickAddPiecesRetry starts the follow-up when a failed add was recorded outside the handler.
// No task has been started yet is a no-op.
func kickAddPiecesRetry() {
	if t := addRetry.Load(); t != nil {
		t.Kick()
	}
}

// follow scans due intents at most maxAddPiecesRetryPasses times, sleeping until the next scheduled retry.
// Kicks that arrive before or during the scan stay on this goroutine.
func (t *AddPiecesRetryTask) follow(ctx context.Context) {
	defer t.endFollow(ctx)
	for pass := 0; pass < maxAddPiecesRetryPasses; pass++ {
		if ctx.Err() != nil {
			return
		}
		t.mu.Lock()
		t.pending = false
		t.mu.Unlock()
		if err := t.Run(ctx); err != nil {
			log.Errorw("addPieces retry pass failed", "error", err)
		}
		wait, ok, err := t.soonestRetryWait(ctx)
		if err != nil {
			log.Errorw("addPieces retry wait", "error", err)
			return
		}
		t.mu.Lock()
		pending := t.pending
		t.mu.Unlock()
		if pending {
			continue
		}
		if !ok {
			return
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// endFollow clears the scheduled flag. One kick that landed after the last scan starts one new follow-up.
// ctx is the follow-up context; a cancelled ctx does not start another.
func (t *AddPiecesRetryTask) endFollow(ctx context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.scheduled = false
	if !t.pending || ctx.Err() != nil {
		return
	}
	t.scheduled = true
	go t.follow(ctx)
}

// soonestRetryWait returns how long until the next scheduled retry.
// ok is false when no non-terminal intent has a future next_retry_at.
func (t *AddPiecesRetryTask) soonestRetryWait(ctx context.Context) (time.Duration, bool, error) {
	var next sql.NullTime
	err := t.db.QueryRow(ctx, `
		SELECT MIN(next_retry_at)
		FROM pdp_piece_add_intents
		WHERE terminal = FALSE
		  AND next_retry_at > CURRENT_TIMESTAMP
	`).Scan(&next)
	if err != nil {
		return 0, false, err
	}
	if !next.Valid {
		return 0, false, nil
	}
	d := time.Until(next.Time)
	if d < 0 {
		d = 0
	}
	return d, true, nil
}

// Run scans retryable intents and resends when their backoff elapses.
func (t *AddPiecesRetryTask) Run(ctx context.Context) error {
	// Select intents whose last attempt landed reverted, failed, or reorged and are due for retry.
	var rows []struct {
		IntentID     int64          `db:"id"`
		Service      string         `db:"service"`
		DataSet      int64          `db:"data_set"`
		ExtraData    []byte         `db:"extra_data"`
		SignedHash   string         `db:"signed_hash"`
		TxStatus     string         `db:"tx_status"`
		TxSuccess    sql.NullBool   `db:"tx_success"`
		RetryCount   int            `db:"retry_count"`
		NextRetryAt  sql.NullTime   `db:"next_retry_at"`
		RevertReason sql.NullString `db:"revert_reason"`
	}
	err := t.db.Select(ctx, &rows, `
		SELECT i.id, i.service, i.data_set, i.extra_data, i.signed_hash,
		       COALESCE(mwe.tx_status, '') AS tx_status,
		       mwe.tx_success,
		       i.retry_count, i.next_retry_at, i.revert_reason
		FROM pdp_piece_add_intents i
		LEFT JOIN message_waits_eth mwe ON LOWER(TRIM(BOTH FROM mwe.signed_tx_hash)) = LOWER(TRIM(BOTH FROM i.signed_hash))
		WHERE i.terminal = FALSE
		  AND i.signed_hash IS NOT NULL
		  AND (
		    (mwe.tx_status = 'confirmed' AND mwe.tx_success = FALSE) OR
		    (mwe.tx_status = 'reorged') OR
		    (mwe.tx_status = 'failed') OR
		    (mwe.tx_status = 'pending' AND i.next_retry_at IS NOT NULL)
		  )
		  AND (i.next_retry_at IS NULL OR i.next_retry_at <= CURRENT_TIMESTAMP)
		LIMIT 128`)
	if err != nil {
		return xerrors.Errorf("selecting retryable add intents: %w", err)
	}
	for _, r := range rows {
		if err := t.retryOne(ctx, r.IntentID, r.Service, r.DataSet, r.ExtraData, r.SignedHash, r.RetryCount); err != nil {
			log.Errorw("addPieces retry failed", "intentId", r.IntentID, "dataSet", r.DataSet, "error", err)
		}
	}
	return nil
}

func (t *AddPiecesRetryTask) retryOne(ctx context.Context, intentID int64, service string, dataSet int64, extraData []byte, lastHash string, retryCount int) error {
	if retryCount >= maxAddPiecesRetryPasses {
		_, err := t.db.Exec(ctx, `
			UPDATE pdp_piece_add_intents
			SET terminal = TRUE, next_retry_at = NULL
			WHERE id = $1 AND terminal = FALSE AND retry_count = $2
		`, intentID, retryCount)
		return err
	}

	setId := big.NewInt(dataSet)

	// Build pieceData from the last attempt rows (grouped by add_message_index).
	pieceBytes, err := t.loadPieceDataBytes(ctx, lastHash)
	if err != nil {
		return err
	}

	// Validate via eth_call to classify current failure cause (if any) and avoid blind resends.
	abiData, err := contract.PDPVerifierMetaData.GetAbi()
	if err != nil {
		return fmt.Errorf("get ABI: %w", err)
	}
	calldata, err := abiData.Pack("addPieces", setId, common.Address{}, pieceBytes, extraData)
	if err != nil {
		return fmt.Errorf("pack addPieces: %w", err)
	}
	from, err := getPDPSenderAddress(ctx, t.db)
	if err != nil {
		return err
	}
	// eth_call as the PDP sender. addPieces checks that caller.
	to := contract.ContractAddresses().PDPVerifier
	_, callErr := t.ethClient.CallContract(ctx, ethereum.CallMsg{From: from, To: &to, Data: calldata}, nil)
	if callErr != nil {
		terminal := isTerminalAddRevert(callErr)
		retrySeconds := backoffAfter(retryCount)
		selector := extractRevertSelector(callErr)
		// A zero wait is the one immediate resend. Anything later waits, and the cap stops the series.
		if terminal || retrySeconds != 0 {
			if !terminal && retryCount+1 >= maxAddPiecesRetryPasses {
				terminal = true
			}
			_, err := t.db.Exec(ctx, `
				UPDATE pdp_piece_add_intents
				SET revert_reason = $1, revert_selector = $2,
				    terminal = $3,
				    retry_count = CASE WHEN $3 THEN retry_count ELSE retry_count + 1 END,
				    next_retry_at = CASE WHEN $3 THEN NULL ELSE CURRENT_TIMESTAMP + ($4 * INTERVAL '1 second') END
				WHERE id = $5 AND retry_count = $6 AND terminal = FALSE`,
				truncateErr(callErr), selector, terminal, retrySeconds, intentID, retryCount)
			return err
		}
	}

	// One node owns this resend. The compare is the retry_count observed by Run.
	claimed, err := t.db.Exec(ctx, `
		UPDATE pdp_piece_add_intents
		SET retry_count = retry_count + 1, next_retry_at = NULL
		WHERE id = $1 AND retry_count = $2 AND terminal = FALSE
		  AND LOWER(TRIM(BOTH FROM signed_hash)) = LOWER(TRIM(BOTH FROM $3))
	`, intentID, retryCount, lastHash)
	if err != nil {
		return err
	}
	if claimed == 0 {
		return nil
	}

	// Prepare unsigned tx. SenderETH estimates gas and assigns the nonce.
	tx := types.NewTransaction(
		0,
		contract.ContractAddresses().PDPVerifier,
		big.NewInt(0),
		0,
		nil,
		calldata,
	)

	hash, err := t.sender.Send(ctx, from, tx, reasonPDPAddPieces)
	if err != nil {
		return err
	}
	newHash := strings.ToLower(hash.Hex())

	// Bind piece_adds to the new hash and update intent.signed_hash.
	_, err = t.db.BeginTransaction(ctx, func(txdb *harmonydb.Tx) (bool, error) {
		// message_waits_eth row
		if _, err := txdb.Exec(`INSERT INTO message_waits_eth (signed_tx_hash, tx_status) VALUES ($1, 'pending') ON CONFLICT DO NOTHING`, newHash); err != nil {
			return false, err
		}
		// Update piece_adds
		if _, err := txdb.Exec(`
			UPDATE pdp_data_set_piece_adds
			SET add_message_hash = $1, add_message_ok = NULL
			WHERE data_set = $2 AND add_message_hash = $3
		`, newHash, dataSet, lastHash); err != nil {
			return false, err
		}
		// Update intent
		if _, err := txdb.Exec(`
			UPDATE pdp_piece_add_intents
			SET signed_hash = $1, next_retry_at = NULL, revert_reason = NULL, revert_selector = NULL
			WHERE id = $2
		`, newHash, intentID); err != nil {
			return false, err
		}
		return true, nil
	}, harmonydb.OptionRetry())
	return err
}

func (t *AddPiecesRetryTask) loadPieceDataBytes(ctx context.Context, addHash string) ([]contract.CidsCid, error) {
	// Sum raw sizes by message index and build v2 bytes
	type row struct {
		Idx     int64  `db:"add_message_index"`
		PieceV1 string `db:"piece"`
		RawSize uint64 `db:"raw_size"`
	}
	var rows []row
	err := t.db.Select(ctx, &rows, `
		SELECT a.add_message_index, a.piece,
		       SUM(pp.piece_raw_size)::BIGINT AS raw_size
		FROM pdp_data_set_piece_adds a
		JOIN pdp_piecerefs pr ON pr.id = a.pdp_pieceref
		JOIN parked_piece_refs ppr ON ppr.ref_id = pr.piece_ref
		JOIN parked_pieces pp ON pp.id = ppr.piece_id
		WHERE LOWER(TRIM(BOTH FROM a.add_message_hash)) = $1
		GROUP BY a.add_message_index, a.piece
		ORDER BY a.add_message_index ASC
	`, strings.ToLower(strings.TrimSpace(addHash)))
	if err != nil {
		return nil, xerrors.Errorf("loading piece add rows: %w", err)
	}
	out := make([]contract.CidsCid, 0, len(rows))
	for _, r := range rows {
		v1, err := pdputil.ParsePieceCid(r.PieceV1)
		if err != nil {
			return nil, err
		}
		v2, err := pdputil.PieceCidV2FromV1(v1.CidV1, r.RawSize)
		if err != nil {
			return nil, err
		}
		out = append(out, contract.CidsCid{Data: v2.CidV2.Bytes()})
	}
	return out, nil
}

func extractRevertSelector(err error) string {
	if err == nil {
		return ""
	}
	// crude: find 0xhhhhhhhh pattern
	s := strings.ToLower(err.Error())
	idx := strings.Index(s, "0x")
	if idx >= 0 && len(s[idx:]) >= 10 {
		hexstr := s[idx+2 : idx+10]
		if _, e := hex.DecodeString(hexstr); e == nil {
			return "0x" + hexstr
		}
	}
	return ""
}

func truncateErr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 512 {
		return s[:512]
	}
	return s
}

func isTerminalAddRevert(err error) bool {
	if err == nil {
		return false
	}
	es := strings.ToLower(err.Error())
	// Data set not live or payment already terminated are terminal.
	return strings.Contains(es, "datasetnotlive") ||
		strings.Contains(es, "datapaymentalreadyterminated") ||
		strings.Contains(es, "nonceused")
}

// backoffAfter returns seconds to wait before another attempt.
// The first failure is immediate. Later waits start at 5 minutes and triple, capped at 2 hours.
func backoffAfter(retryCount int) int {
	if retryCount <= 0 {
		return 0
	}
	seconds := 5 * 60
	for n := 1; n < retryCount; n++ {
		seconds *= 3
		if seconds >= 2*60*60 {
			return 2 * 60 * 60
		}
	}
	return seconds
}

// getPDPSenderAddress returns the first ETH key with role 'pdp'.
func getPDPSenderAddress(ctx context.Context, db *harmonydb.DB) (common.Address, error) {
	var addr string
	if err := db.QueryRow(ctx, `SELECT address FROM eth_keys WHERE role = 'pdp' LIMIT 1`).Scan(&addr); err != nil {
		return common.Address{}, xerrors.Errorf("select pdp eth key: %w", err)
	}
	return common.HexToAddress(addr), nil
}
