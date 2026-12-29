package message

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/build"
)

const (
	// ethReorgWatchEpochs is how long after inclusion (or send, while still pending)
	// we keep checking that our ETH txs remain on the canonical chain and republish
	// the same signed bytes if they disappear. 30 epochs is about 15 minutes on
	// mainnet/calibnet.
	ethReorgWatchEpochs = 30
)

// ethTxNonceLostHook runs when a watched ETH tx is gone and its nonce can no longer
// carry that signed payload. Nil skips it.
var ethTxNonceLostHook atomic.Value

// RegisterEthTxNonceLost sets the callback for a dropped ETH send whose nonce is spent.
// waitHash is message_waits_eth.signed_tx_hash; sendReason is message_sends_eth.send_reason.
// Nil clears it.
func RegisterEthTxNonceLost(fn func(ctx context.Context, waitHash, sendReason string)) {
	if fn == nil {
		ethTxNonceLostHook.Store(func(context.Context, string, string) {})
		return
	}
	ethTxNonceLostHook.Store(fn)
}

func notifyEthTxNonceLost(ctx context.Context, waitHash, sendReason string) {
	fn, _ := ethTxNonceLostHook.Load().(func(context.Context, string, string))
	if fn == nil {
		return
	}
	fn(ctx, waitHash, sendReason)
}

type ethReorgCandidate struct {
	WaitHash     string        `db:"wait_hash"`
	ChainHash    string        `db:"chain_hash"`
	SignedTx     []byte        `db:"signed_tx"`
	ConfirmEpoch sql.NullInt64 `db:"confirmed_block_number"`
	TxStatus     string        `db:"tx_status"`
	SendReason   string        `db:"send_reason"`
}

// republishDroppedEthTxs re-broadcasts recent successful sends whose receipts left the chain.
// Underpriced / RBF rejection is left to the fee replacer. A true nonce-too-low notifies
// RegisterEthTxNonceLost so reason-specific recovery (for example addPieces retry) can run.
func (mw *MessageWatcherEth) republishDroppedEthTxs(ctx context.Context, head int64) {
	if mw.db == nil {
		return
	}
	minConfirm := head - ethReorgWatchEpochs
	if minConfirm < 0 {
		minConfirm = 0
	}
	pendingSince := time.Now().UTC().Add(
		-time.Duration(ethReorgWatchEpochs) * time.Duration(build.BlockDelaySecs) * time.Second,
	)

	var candidates []ethReorgCandidate
	err := mw.db.Select(ctx, &candidates, `
		SELECT
			LOWER(TRIM(BOTH FROM mse.signed_hash)) AS wait_hash,
			LOWER(TRIM(BOTH FROM COALESCE(
				NULLIF(TRIM(BOTH FROM mwe.confirmed_tx_hash), ''),
				latest.signed_hash,
				mse.signed_hash
			))) AS chain_hash,
			COALESCE(
				confirmed_repl.signed_tx,
				CASE
					WHEN NULLIF(TRIM(BOTH FROM mwe.confirmed_tx_hash), '') IS NOT NULL
						AND LOWER(TRIM(BOTH FROM mwe.confirmed_tx_hash)) = LOWER(TRIM(BOTH FROM mse.signed_hash))
					THEN mse.signed_tx
				END,
				latest.signed_tx,
				mse.signed_tx
			) AS signed_tx,
			mwe.confirmed_block_number,
			mwe.tx_status,
			mse.send_reason
		FROM message_sends_eth mse
		INNER JOIN message_waits_eth mwe
			ON LOWER(TRIM(BOTH FROM mwe.signed_tx_hash)) = LOWER(TRIM(BOTH FROM mse.signed_hash))
		LEFT JOIN LATERAL (
			SELECT r.signed_hash, r.signed_tx
			FROM message_send_eth_replacements r
			WHERE r.original_signed_hash = LOWER(TRIM(BOTH FROM mse.signed_hash))
				AND r.send_success = TRUE
				AND r.signed_hash IS NOT NULL
				AND r.signed_tx IS NOT NULL
				AND NOT EXISTS (
					SELECT 1
					FROM message_send_eth_replacements next
					WHERE next.original_signed_hash = r.original_signed_hash
						AND next.send_success = TRUE
						AND next.replaces_signed_hash = r.signed_hash
				)
			LIMIT 1
		) latest ON TRUE
		LEFT JOIN LATERAL (
			SELECT r.signed_tx
			FROM message_send_eth_replacements r
			WHERE LOWER(TRIM(BOTH FROM r.signed_hash)) = LOWER(TRIM(BOTH FROM mwe.confirmed_tx_hash))
				AND r.signed_tx IS NOT NULL
			LIMIT 1
		) confirmed_repl ON NULLIF(TRIM(BOTH FROM mwe.confirmed_tx_hash), '') IS NOT NULL
		WHERE mse.send_success = TRUE
			AND mse.signed_tx IS NOT NULL
			AND mse.signed_hash IS NOT NULL
			AND (
				(mwe.tx_status = 'confirmed'
					AND mwe.confirmed_block_number IS NOT NULL
					AND mwe.confirmed_block_number >= $1)
				OR
				(mwe.tx_status = 'pending'
					AND mse.send_time IS NOT NULL
					AND mse.send_time >= $2)
			)
	`, minConfirm, pendingSince)
	if err != nil {
		log.Errorw("selecting eth reorg republish candidates", "error", err)
		return
	}

	for _, c := range candidates {
		if ctx.Err() != nil {
			return
		}
		if err := mw.checkEthReorgCandidate(ctx, c); err != nil {
			log.Errorw("eth reorg republish check failed",
				"wait_hash", c.WaitHash, "chain_hash", c.ChainHash, "send_reason", c.SendReason, "error", err)
		}
	}
}

// checkEthReorgCandidate inspects one send inside the watch window with stored signed bytes.
func (mw *MessageWatcherEth) checkEthReorgCandidate(ctx context.Context, c ethReorgCandidate) error {
	if len(c.SignedTx) == 0 {
		return nil
	}
	chainHash := common.HexToHash(c.ChainHash)

	ethCtx, cancel := context.WithTimeout(ctx, mw.ethCallTimeout)
	receipt, err := mw.api.TransactionReceipt(ethCtx, chainHash)
	cancel()
	if err != nil && !errors.Is(err, ethereum.NotFound) {
		return xerrors.Errorf("receipt %s: %w", c.ChainHash, err)
	}
	if receipt != nil {
		if mw.afterEthReincludeFn != nil {
			return mw.afterEthReincludeFn(ctx, c, receipt)
		}
		return mw.maybeUpdateEthConfirmHeight(ctx, c, receipt)
	}

	ethCtx, cancel = context.WithTimeout(ctx, mw.ethCallTimeout)
	_, pending, err := mw.api.TransactionByHash(ethCtx, chainHash)
	cancel()
	if err != nil && !errors.Is(err, ethereum.NotFound) {
		return xerrors.Errorf("tx by hash %s: %w", c.ChainHash, err)
	}
	if pending || err == nil {
		return nil
	}

	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(c.SignedTx); err != nil {
		return xerrors.Errorf("unmarshal signed tx %s: %w", c.ChainHash, err)
	}

	ethCtx, cancel = context.WithTimeout(ctx, mw.ethCallTimeout)
	sendErr := mw.api.SendTransaction(ethCtx, tx)
	cancel()

	if sendErr == nil || isAlreadyKnownEthSend(sendErr) {
		log.Infow("republished eth tx after reorg/drop",
			"wait_hash", c.WaitHash, "chain_hash", c.ChainHash, "send_reason", c.SendReason)
		if mw.afterEthRepublishFn != nil {
			return mw.afterEthRepublishFn(ctx, c)
		}
		return mw.resetEthWaitPending(ctx, c)
	}
	if isFeeBumpOwnedEthSend(sendErr) {
		log.Debugw("eth reorg republish deferred to fee replacer",
			"wait_hash", c.WaitHash, "chain_hash", c.ChainHash, "error", sendErr)
		return nil
	}
	if isNonceConsumedEthSend(sendErr) {
		log.Warnw("eth tx nonce consumed after reorg/drop",
			"wait_hash", c.WaitHash, "chain_hash", c.ChainHash, "send_reason", c.SendReason, "error", sendErr)
		if mw.afterEthNonceLostFn != nil {
			return mw.afterEthNonceLostFn(ctx, c)
		}
		if err := mw.markEthWaitReorged(ctx, c.WaitHash); err != nil {
			return err
		}
		notifyEthTxNonceLost(ctx, c.WaitHash, c.SendReason)
		return nil
	}
	return xerrors.Errorf("republish %s: %w", c.ChainHash, sendErr)
}

// maybeUpdateEthConfirmHeight moves the stored confirmation height when the same
// tx was re-included at a new block so the watch window follows it.
func (mw *MessageWatcherEth) maybeUpdateEthConfirmHeight(ctx context.Context, c ethReorgCandidate, receipt *types.Receipt) error {
	if c.TxStatus != "confirmed" || !c.ConfirmEpoch.Valid {
		return nil
	}
	newHeight := int64(receipt.BlockNumber.Uint64())
	if newHeight == c.ConfirmEpoch.Int64 {
		return nil
	}
	receiptJSON, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	_, err = mw.db.Exec(ctx, `
		UPDATE message_waits_eth
		SET confirmed_block_number = $1,
		    confirmed_tx_hash = $2,
		    tx_receipt = $3
		WHERE signed_tx_hash = $4
		  AND confirmed_block_number = $5
	`, newHeight, receipt.TxHash.Hex(), receiptJSON, c.WaitHash, c.ConfirmEpoch.Int64)
	if err != nil {
		return xerrors.Errorf("update confirm height for %s: %w", c.WaitHash, err)
	}
	log.Infow("eth tx re-included at new height",
		"wait_hash", c.WaitHash, "old_height", c.ConfirmEpoch.Int64, "new_height", newHeight)
	return nil
}

// resetEthWaitPending clears confirmation so the pending confirmer can land the tx again.
func (mw *MessageWatcherEth) resetEthWaitPending(ctx context.Context, c ethReorgCandidate) error {
	if c.ConfirmEpoch.Valid {
		_, err := mw.db.Exec(ctx, `
			UPDATE message_waits_eth
			SET tx_status = 'pending',
			    tx_success = NULL,
			    tx_receipt = NULL,
			    confirmed_block_number = NULL,
			    confirmed_tx_hash = NULL,
			    confirmed_tx_data = NULL,
			    waiter_machine_id = NULL
			WHERE signed_tx_hash = $1
			  AND confirmed_block_number = $2
		`, c.WaitHash, c.ConfirmEpoch.Int64)
		return err
	}
	_, err := mw.db.Exec(ctx, `
		UPDATE message_waits_eth
		SET tx_status = 'pending',
		    tx_success = NULL,
		    tx_receipt = NULL,
		    confirmed_block_number = NULL,
		    confirmed_tx_hash = NULL,
		    confirmed_tx_data = NULL,
		    waiter_machine_id = NULL
		WHERE signed_tx_hash = $1
		  AND tx_status = 'pending'
	`, c.WaitHash)
	return err
}

// markEthWaitReorged records that the wait's inclusion was lost and the nonce is spent.
func (mw *MessageWatcherEth) markEthWaitReorged(ctx context.Context, waitHash string) error {
	_, err := mw.db.Exec(ctx, `
		UPDATE message_waits_eth
		SET tx_status = 'reorged',
		    tx_success = NULL,
		    tx_receipt = NULL,
		    confirmed_block_number = NULL,
		    confirmed_tx_hash = NULL,
		    confirmed_tx_data = NULL,
		    waiter_machine_id = NULL
		WHERE signed_tx_hash = $1
	`, waitHash)
	return err
}

// isAlreadyKnownEthSend reports a duplicate-mempool / already-known accept for the same signed tx.
func isAlreadyKnownEthSend(err error) bool {
	if err == nil {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already known") ||
		strings.Contains(msg, "message with nonce already exists") ||
		strings.Contains(msg, "already known transaction")
}

// isFeeBumpOwnedEthSend reports a rejection that means a higher-fee replacement owns the nonce.
// The eth fee replacer handles those; this path must not start a new-nonce retry.
func isFeeBumpOwnedEthSend(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "replacement transaction underpriced") ||
		strings.Contains(msg, "replace by fee has too low")
}

// isNonceConsumedEthSend reports that this nonce can no longer carry the original signed tx.
func isNonceConsumedEthSend(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "nonce too low") ||
		strings.Contains(msg, "nonce has already been used")
}
