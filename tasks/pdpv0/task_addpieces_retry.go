package pdpv0

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/tasks/message"
)

// AddPiecesRetryTask retries addPieces after revert, reorg, or marked-lost outcomes
// using the intent and piece_adds rows recorded before the original send.
type AddPiecesRetryTask struct {
	db        *harmonydb.DB
	ethClient ethchain.EthClient
	sender    *message.SenderETH
}

func NewAddPiecesRetryTask(db *harmonydb.DB, ethClient ethchain.EthClient, sender *message.SenderETH) *AddPiecesRetryTask {
	return &AddPiecesRetryTask{db: db, ethClient: ethClient, sender: sender}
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
		    (mwe.tx_status = 'failed')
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
	// eth_call
	_, callErr := t.ethClient.CallContract(ctx, ethCallMsg(contract.ContractAddresses().PDPVerifier, calldata), nil)
	if callErr != nil {
		terminal := isTerminalAddRevert(callErr)
		next := backoffAfter(retryCount)
		selector := extractRevertSelector(callErr)
		// Record classification and schedule next attempt (or terminal).
		_, _ = t.db.Exec(ctx, `
			UPDATE pdp_piece_add_intents
			SET revert_reason = $1, revert_selector = $2,
			    terminal = $3,
			    retry_count = CASE WHEN $3 THEN retry_count ELSE retry_count + 1 END,
			    next_retry_at = CASE WHEN $3 THEN NULL ELSE CURRENT_TIMESTAMP + $4::INTERVAL END
			WHERE id = $5`, truncateErr(callErr), selector, terminal, next, intentID)
		if terminal {
			return nil
		}
		// Defer resend until backoff if not yet due.
		if next != "0 seconds" {
			return nil
		}
	}

	// Prepare unsigned tx (gas estimated later with overestimate).
	tx := types.NewTransaction(
		0,
		contract.ContractAddresses().PDPVerifier,
		big.NewInt(0),
		0,
		nil,
		calldata,
	)

	// Send with gas overestimate for robustness.
	from, err := getPDPSenderAddress(ctx, t.db)
	if err != nil {
		return err
	}
	const addPiecesGasOverestimate = 1.25
	hash, err := t.sender.SendWithGasOverestimate(ctx, from, tx, "pdp-addpieces-retry", addPiecesGasOverestimate)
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
		v1, err := ParsePieceCid(r.PieceV1)
		if err != nil {
			return nil, err
		}
		v2, err := PieceCidV2FromV1(v1.CidV1, r.RawSize)
		if err != nil {
			return nil, err
		}
		out = append(out, contract.CidsCid{Data: v2.CidV2.Bytes()})
	}
	return out, nil
}

func ethCallMsg(to common.Address, data []byte) (msg types.Message) {
	return types.NewMessage(common.Address{}, &to, 0, big.NewInt(0), 0, big.NewInt(0), big.NewInt(0), big.NewInt(0), data, nil, false)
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

// Backoff progression: 0s (immediate retry once), 5m, 15m, 45m, 2h (cap).
func backoffAfter(retryCount int) string {
	switch retryCount {
	case 0:
		return "0 seconds"
	case 1:
		return "5 minutes"
	case 2:
		return "15 minutes"
	case 3:
		return "45 minutes"
	default:
		return "2 hours"
	}
}

// getPDPSenderAddress returns the first ETH key with role 'pdp'.
func getPDPSenderAddress(ctx context.Context, db *harmonydb.DB) (common.Address, error) {
	var addr string
	if err := db.QueryRow(ctx, `SELECT address FROM eth_keys WHERE role = 'pdp' LIMIT 1`).Scan(&addr); err != nil {
		return common.Address{}, xerrors.Errorf("select pdp eth key: %w", err)
	}
	return common.HexToAddress(addr), nil
}
