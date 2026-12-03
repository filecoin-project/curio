package pdp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
)

const (
	addIntentReplay   = "replay"
	addIntentInFlight = "inflight"
	addIntentRetry    = "retry"
	addIntentReuse    = "reuse"
)

// addPiecesFailedHook runs from the addPieces handler defer after Send returns an error.
var addPiecesFailedHook atomic.Value

// RegisterAddPiecesFailed sets the callback for a failed addPieces send.
// The callback is invoked after the handler writes its response. Nil clears it.
func RegisterAddPiecesFailed(fn func(context.Context)) {
	if fn == nil {
		addPiecesFailedHook.Store(func(context.Context) {})
		return
	}
	addPiecesFailedHook.Store(fn)
}

// notifyAddPiecesFailed runs the registered callback. The handler has already released this send.
func notifyAddPiecesFailed(ctx context.Context) {
	fn, _ := addPiecesFailedHook.Load().(func(context.Context))
	if fn == nil {
		return
	}
	fn(ctx)
}

// claimAddIntent records the idempotency row for this extraData, or reuses one
// whose pieces are gone. owns is true when this caller must broadcast.
// signed is set when an earlier send is still the result to return.
func (p *PDPService) claimAddIntent(
	ctx context.Context,
	serviceLabel string,
	dataSetID uint64,
	extraDataHash []byte,
	extraData []byte,
	payerLockup, payerRate, payerOneTime *big.Int,
	payerToken string,
	pieces []AddPieceRequest,
	subPieceInfoMap map[string]*SubPieceInfo,
	mustIndex bool,
) (intentID int64, signed sql.NullString, owns bool, err error) {
	_, err = p.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		var claimErr error
		intentID, signed, owns, claimErr = p.claimAddIntentTx(tx, serviceLabel, dataSetID, extraDataHash, extraData, payerLockup, payerRate, payerOneTime, payerToken, pieces, subPieceInfoMap, mustIndex)
		if claimErr != nil {
			return false, claimErr
		}
		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		return 0, sql.NullString{}, false, err
	}
	return intentID, signed, owns, nil
}

// claimAddIntentTx inserts or reclaims the intent inside the caller's transaction.
// The caller has already checked that the data set belongs to serviceLabel.
func (p *PDPService) claimAddIntentTx(
	tx *harmonydb.Tx,
	serviceLabel string,
	dataSetID uint64,
	extraDataHash []byte,
	extraData []byte,
	payerLockup, payerRate, payerOneTime *big.Int,
	payerToken string,
	pieces []AddPieceRequest,
	subPieceInfoMap map[string]*SubPieceInfo,
	mustIndex bool,
) (int64, sql.NullString, bool, error) {
	for range 2 {
		id, signed, inserted, err := insertAddIntent(tx, serviceLabel, dataSetID, extraDataHash, extraData, payerLockup, payerRate, payerOneTime, payerToken)
		if err != nil {
			return 0, sql.NullString{}, false, err
		}
		if inserted {
			if err := p.recordIntentPieceAdds(tx, serviceLabel, dataSetID, id, pieces, subPieceInfoMap, mustIndex); err != nil {
				return 0, sql.NullString{}, false, err
			}
			return id, sql.NullString{}, true, nil
		}

		action, err := classifyAddIntent(tx, id)
		if err != nil {
			return 0, sql.NullString{}, false, err
		}
		switch action {
		case addIntentReplay:
			return id, signed, false, nil
		case addIntentInFlight, addIntentRetry:
			// A retryable failure stays owned by AddPiecesRetryTask. This request must not send again.
			return id, sql.NullString{}, false, nil
		case addIntentReuse:
			hash := ""
			if signed.Valid {
				hash = signed.String
			}
			if err := releaseAddIntent(tx, dataSetID, id, hash); err != nil {
				return 0, sql.NullString{}, false, err
			}
		default:
			return 0, sql.NullString{}, false, fmt.Errorf("unknown add intent action %q", action)
		}
	}
	return 0, sql.NullString{}, false, fmt.Errorf("add intent for data set %d remained claimed", dataSetID)
}

// releaseAddIntentAfterSendError drops the intent and the placeholder piece-add
// rows after Send returns an error. Those rows would otherwise pin the piece
// against deletion and reject a later add of the same extraData.
func (p *PDPService) releaseAddIntentAfterSendError(dataSetID uint64, intentID int64) {
	relCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := p.db.BeginTransaction(relCtx, func(tx *harmonydb.Tx) (bool, error) {
		if err := releaseAddIntent(tx, dataSetID, intentID, ""); err != nil {
			return false, err
		}
		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		log.Errorw("failed to release add intent after send error", "intentID", intentID, "dataSetId", dataSetID, "error", err)
	}
}

// recordIntentPieceAdds inserts the pre-send piece-add rows for an intent this caller owns.
func (p *PDPService) recordIntentPieceAdds(
	tx *harmonydb.Tx,
	serviceLabel string,
	dataSetID uint64,
	intentID int64,
	pieces []AddPieceRequest,
	subPieceInfoMap map[string]*SubPieceInfo,
	mustIndex bool,
) error {
	if err := p.insertPieceAdds(tx, &dataSetID, addIntentPlaceholder(intentID), pieces, subPieceInfoMap); err != nil {
		return err
	}
	if !mustIndex {
		return nil
	}
	subPieceRefIDs := make([]int64, 0, len(subPieceInfoMap))
	for _, info := range subPieceInfoMap {
		subPieceRefIDs = append(subPieceRefIDs, info.PDPPieceRefID)
	}
	return EnableIndexingForPiecesInTx(tx, serviceLabel, subPieceRefIDs)
}

// insertAddIntent inserts the idempotency row. inserted is false when the unique key already exists.
func insertAddIntent(tx *harmonydb.Tx, serviceLabel string, dataSetID uint64, extraDataHash, extraData []byte, payerLockup, payerRate, payerOneTime *big.Int, payerToken string) (int64, sql.NullString, bool, error) {
	var id int64
	var signed sql.NullString
	err := tx.QueryRow(`
		INSERT INTO pdp_piece_add_intents (
			service, data_set, extra_data_hash, extra_data,
			payer_lockup_delta, payer_rate_delta, payer_one_time, payer_token
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (service, data_set, extra_data_hash) DO NOTHING
		RETURNING id, signed_hash
	`, serviceLabel, dataSetID, extraDataHash, nullableBytes(extraData),
		bigIntArgOrNull(payerLockup), bigIntArgOrNull(payerRate), bigIntArgOrNull(payerOneTime), nullableString(payerToken),
	).Scan(&id, &signed)
	if err == nil {
		return id, signed, true, nil
	}
	if !isNoRows(err) {
		return 0, sql.NullString{}, false, fmt.Errorf("insert add intent: %w", err)
	}
	err = tx.QueryRow(`
		SELECT id, signed_hash
		FROM pdp_piece_add_intents
		WHERE service = $1 AND data_set = $2 AND extra_data_hash = $3
		LIMIT 1
	`, serviceLabel, dataSetID, extraDataHash).Scan(&id, &signed)
	if err != nil {
		return 0, sql.NullString{}, false, fmt.Errorf("select existing add intent: %w", err)
	}
	return id, signed, false, nil
}

// classifyAddIntent reports whether an existing intent should be returned as the
// current add, left to the in-flight sender, kept for AddPiecesRetryTask, or deleted
// so the piece can be added again.
// replay: a pending or confirmed add still has its pieces.
// inflight: this caller did not insert the row and Send has not stored a hash yet.
// retry: the send reverted, failed, or reorged. The row stays for AddPiecesRetryTask.
// reuse: the add succeeded and its pieces were deleted, so the same extraData can be added again.
func classifyAddIntent(tx *harmonydb.Tx, intentID int64) (string, error) {
	var action string
	err := tx.QueryRow(`
		SELECT CASE
			WHEN i.signed_hash IS NULL OR btrim(i.signed_hash) = '' THEN
				CASE WHEN EXISTS (
					SELECT 1 FROM pdp_data_set_piece_adds a
					WHERE a.data_set = i.data_set
					  AND a.pieces_added = FALSE
					  AND (a.add_message_ok IS NULL OR a.add_message_ok = TRUE)
					  AND a.add_message_hash = 'intent:' || i.id::text
				) THEN 'inflight' ELSE 'reuse' END
			WHEN EXISTS (
				SELECT 1 FROM message_waits_eth m
				WHERE LOWER(TRIM(BOTH FROM m.signed_tx_hash)) = LOWER(TRIM(BOTH FROM i.signed_hash))
				  AND m.tx_status = 'pending'
			) THEN 'replay'
			WHEN EXISTS (
				SELECT 1 FROM message_waits_eth m
				WHERE LOWER(TRIM(BOTH FROM m.signed_tx_hash)) = LOWER(TRIM(BOTH FROM i.signed_hash))
				  AND m.tx_status = 'confirmed'
				  AND m.tx_success IS TRUE
			) AND (
				EXISTS (
					SELECT 1 FROM pdp_data_set_pieces p
					WHERE p.data_set = i.data_set
					  AND LOWER(TRIM(BOTH FROM p.add_message_hash)) = LOWER(TRIM(BOTH FROM i.signed_hash))
					  AND p.removed IS NOT TRUE
				) OR EXISTS (
					SELECT 1 FROM pdp_data_set_piece_adds a
					WHERE a.data_set = i.data_set
					  AND LOWER(TRIM(BOTH FROM a.add_message_hash)) = LOWER(TRIM(BOTH FROM i.signed_hash))
					  AND a.pieces_added = FALSE
					  AND a.add_message_ok IS TRUE
				)
			) THEN 'replay'
			WHEN EXISTS (
				SELECT 1 FROM message_waits_eth m
				WHERE LOWER(TRIM(BOTH FROM m.signed_tx_hash)) = LOWER(TRIM(BOTH FROM i.signed_hash))
				  AND (
					m.tx_status = 'failed'
					OR m.tx_status = 'reorged'
					OR (m.tx_status = 'confirmed' AND m.tx_success IS FALSE)
				  )
			) THEN 'retry'
			ELSE 'reuse'
		END
		FROM pdp_piece_add_intents i
		WHERE i.id = $1
	`, intentID).Scan(&action)
	if err != nil {
		return "", fmt.Errorf("classify add intent %d: %w", intentID, err)
	}
	return action, nil
}

// releaseAddIntent deletes the intent and any piece-add rows that still pin its
// piecerefs. The caller has decided the add is not pending and has no live pieces.
// signedHash may be empty when Send never returned a hash.
func releaseAddIntent(tx *harmonydb.Tx, dataSetID uint64, intentID int64, signedHash string) error {
	hashes := []string{addIntentPlaceholder(intentID)}
	if strings.TrimSpace(signedHash) != "" {
		hashes = append(hashes, strings.ToLower(strings.TrimSpace(signedHash)))
	}
	_, err := tx.Exec(`
		DELETE FROM pdp_data_set_piece_adds
		WHERE data_set = $1
		  AND pieces_added = FALSE
		  AND (add_message_ok IS NULL OR add_message_ok = TRUE)
		  AND add_message_hash = ANY($2)
	`, dataSetID, hashes)
	if err != nil {
		return fmt.Errorf("release pinning piece adds for intent %d: %w", intentID, err)
	}
	_, err = tx.Exec(`DELETE FROM pdp_piece_add_intents WHERE id = $1`, intentID)
	if err != nil {
		return fmt.Errorf("release add intent %d: %w", intentID, err)
	}
	return nil
}

// ClearAddIntentForRemovedPiece deletes a piece Curio has confirmed is not live.
// When that was the last live piece for the add, it also deletes the intent so
// the same extraData can be added again.
func ClearAddIntentForRemovedPiece(tx *harmonydb.Tx, dataSetID, pieceID int64) error {
	var hash string
	err := tx.QueryRow(`
		DELETE FROM pdp_data_set_pieces
		WHERE data_set = $1 AND piece_id = $2 AND removed = TRUE
		RETURNING add_message_hash
	`, dataSetID, pieceID).Scan(&hash)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return xerrors.Errorf("delete removed piece %d from data set %d: %w", pieceID, dataSetID, err)
	}

	_, err = tx.Exec(`
		DELETE FROM pdp_piece_add_intents i
		WHERE i.data_set = $1
		  AND LOWER(TRIM(BOTH FROM i.signed_hash)) = LOWER(TRIM(BOTH FROM $2))
		  AND NOT EXISTS (
			SELECT 1 FROM pdp_data_set_pieces p
			WHERE p.data_set = $1
			  AND LOWER(TRIM(BOTH FROM p.add_message_hash)) = LOWER(TRIM(BOTH FROM $2))
			  AND p.removed IS NOT TRUE
		  )
	`, dataSetID, hash)
	if err != nil {
		return xerrors.Errorf("clear add intent for removed piece %d: %w", pieceID, err)
	}
	return nil
}

func addIntentPlaceholder(intentID int64) string {
	return fmt.Sprintf("intent:%d", intentID)
}

// isNoRows reports a query that matched nothing. INSERT ... ON CONFLICT DO NOTHING
// returns no row when the intent already exists, and harmonydb may wrap that error.
func isNoRows(err error) bool {
	return err != nil && (errors.Is(err, pgx.ErrNoRows) || strings.Contains(strings.ToLower(err.Error()), "no rows"))
}
