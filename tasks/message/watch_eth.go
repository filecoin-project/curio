package message

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/lib/chainsched"
	"github.com/filecoin-project/curio/lib/ethchain"

	types2 "github.com/filecoin-project/lotus/chain/types"
)

const (
	// defaultEthCallTimeout is the timeout for sets of Ethereum client calls per transaction
	// (i.e. receipt and transaction data)
	defaultEthCallTimeout = 30 * time.Second
	MinEthConfidence      = 1
)

// ethTxFailedHook runs after a wait is stored as a failed receipt. Nil skips it.
var ethTxFailedHook atomic.Value

// RegisterEthTxFailed sets the callback for a confirmed transaction whose receipt failed.
// The callback runs after the wait row is updated. Nil clears it.
func RegisterEthTxFailed(fn func(context.Context)) {
	if fn == nil {
		ethTxFailedHook.Store(func(context.Context) {})
		return
	}
	ethTxFailedHook.Store(fn)
}

func notifyEthTxFailed(ctx context.Context) {
	fn, _ := ethTxFailedHook.Load().(func(context.Context))
	if fn == nil {
		return
	}
	fn(ctx)
}

// EthClient is an interface for the Ethereum client operations we need
type EthClient interface {
	TransactionReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error)
	TransactionByHash(ctx context.Context, txHash common.Hash) (tx *types.Transaction, isPending bool, err error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	SendTransaction(ctx context.Context, tx *types.Transaction) error
}

// TaskEngine is an interface for the parts of harmonytask.TaskEngine we need
type TaskEngine interface {
	ResourcesAvailable() resources.Resources
}

type MessageWatcherEth struct {
	db    *harmonydb.DB
	txMgr EthTransactionManager
	ht    TaskEngine
	api   EthClient

	stopping, stopped chan struct{}

	updateCh        chan struct{}
	bestBlockNumber atomic.Pointer[big.Int]

	// ethCallTimeout is the timeout for Ethereum client calls
	ethCallTimeout time.Duration

	// Test overrides for the 30-epoch reorg republish path. Nil uses production.
	afterEthReincludeFn func(context.Context, ethReorgCandidate, *types.Receipt) error
	afterEthRepublishFn func(context.Context, ethReorgCandidate) error
	afterEthNonceLostFn func(context.Context, ethReorgCandidate) error
}

func NewMessageWatcherEth(db *harmonydb.DB, ht *harmonytask.TaskEngine, pcs *chainsched.CurioChainSched, api ethchain.EthClient) (*MessageWatcherEth, error) {
	mw := &MessageWatcherEth{
		db:             db,
		txMgr:          NewHarmonyEthTxManager(db),
		ht:             ht,
		api:            api,
		stopping:       make(chan struct{}),
		stopped:        make(chan struct{}),
		updateCh:       make(chan struct{}, 1),
		ethCallTimeout: defaultEthCallTimeout,
	}
	go mw.run()
	if err := pcs.AddWatcher(mw.processHeadChange); err != nil {
		return nil, err
	}
	return mw, nil
}

func (mw *MessageWatcherEth) run() {
	defer close(mw.stopped)
	log.Infow("MessageWatcherEth started")

	for {
		select {
		case <-mw.stopping:
			log.Infow("MessageWatcherEth stopping")
			// TODO: cleanup assignments
			return
		case <-mw.updateCh:
			log.Debugw("MessageWatcherEth update triggered")
			mw.update()
		}
	}
}

func (mw *MessageWatcherEth) update() {
	ctx := context.Background()

	bestBlockNumber := mw.bestBlockNumber.Load()
	log.Debugw("MessageWatcherEth update starting", "bestBlockNumber", bestBlockNumber)

	confirmedBlockNumber := new(big.Int).Sub(bestBlockNumber, big.NewInt(MinEthConfidence))
	if confirmedBlockNumber.Sign() < 0 {
		// Not enough blocks yet
		log.Debugw("Not enough blocks for confirmations", "bestBlockNumber", bestBlockNumber, "minConfidence", MinEthConfidence)
		return
	}

	machineID := mw.ht.ResourcesAvailable().MachineID

	// Assign pending transactions with null owner to ourselves
	{
		n, err := mw.txMgr.AssignPendingToMachine(ctx, int64(machineID))
		if err != nil {
			log.Errorf("failed to assign pending transactions: %+v", err)
			return
		}
		if n > 0 {
			log.Infow("Assigned orphaned pending transactions", "count", n, "machineID", machineID)
		}
	}

	// Get transactions assigned to us
	pendingTxs, err := mw.txMgr.GetPendingForMachine(ctx, int64(machineID))
	if err != nil {
		log.Errorf("failed to get assigned transactions: %+v", err)
		return
	}

	if n := len(pendingTxs); n > 0 {
		log.Infow("Processing pending transactions", "count", n, "machineID", machineID)
	}
	// Track statistics
	var processed, stillPending, waitingConfirmations, confirmed, errorCount int

	// Check if any of the transactions we have assigned are now confirmed
	for _, pendingTx := range pendingTxs {
		processed++
		processStart := time.Now()

		ethCtx, ethCancel := context.WithTimeout(ctx, mw.ethCallTimeout)

		// An earlier replacement or the original may land before the latest attempt.
		// Keep all DB updates on WaitHash regardless of which transaction is found.
		var receipt *types.Receipt
		lookupHash := common.HexToHash(pendingTx.WaitHash)
		err := ethereum.NotFound
		for _, hash := range pendingTx.LookupHashes {
			lookupHash = common.HexToHash(hash)
			log.Debugw("Checking transaction", "waitHash", pendingTx.WaitHash, "lookupHash", lookupHash.Hex())
			receipt, err = mw.api.TransactionReceipt(ethCtx, lookupHash)
			if !errors.Is(err, ethereum.NotFound) {
				break
			}
		}
		if err != nil {
			ethCancel()
			if errors.Is(err, ethereum.NotFound) {
				// Transaction is still pending
				stillPending++
				log.Debugw("Transaction still pending", "waitHash", pendingTx.WaitHash, "lookupHash", lookupHash.Hex())
				continue
			}
			if errors.Is(err, context.DeadlineExceeded) {
				errorCount++
				log.Debugw("Eth calls timed out - continuing with next tx",
					"waitHash", pendingTx.WaitHash,
					"lookupHash", lookupHash.Hex())
				continue
			}
			errorCount++
			log.Errorw("Failed to get transaction receipt - continuing with next tx",
				"waitHash", pendingTx.WaitHash,
				"lookupHash", lookupHash.Hex(),
				"error", err,
				"errorType", fmt.Sprintf("%T", err))
			continue
		}

		// Transaction receipt found
		log.Debugw("Transaction receipt found",
			"waitHash", pendingTx.WaitHash,
			"lookupHash", lookupHash.Hex(),
			"blockNumber", receipt.BlockNumber,
			"status", receipt.Status)

		// Check if the transaction has enough confirmations
		confirmations := new(big.Int).Sub(bestBlockNumber, receipt.BlockNumber)
		if confirmations.Cmp(big.NewInt(MinEthConfidence)) < 0 {
			ethCancel()
			// Not enough confirmations yet
			waitingConfirmations++
			log.Debugw("Transaction waiting for confirmations",
				"waitHash", pendingTx.WaitHash,
				"lookupHash", lookupHash.Hex(),
				"confirmations", confirmations,
				"required", MinEthConfidence,
				"blockNumber", receipt.BlockNumber)
			continue
		}

		// Get the transaction data using same timeout context
		txData, _, err := mw.api.TransactionByHash(ethCtx, lookupHash)
		ethCancel()

		if err != nil {
			if errors.Is(err, ethereum.NotFound) {
				errorCount++
				log.Errorw("Transaction data not found - continuing", "waitHash", pendingTx.WaitHash, "lookupHash", lookupHash.Hex())
				continue
			}
			if errors.Is(err, context.DeadlineExceeded) {
				errorCount++
				log.Debugw("Eth calls timed out - continuing with next tx",
					"waitHash", pendingTx.WaitHash,
					"lookupHash", lookupHash.Hex())
				continue
			}
			errorCount++
			log.Errorw("Failed to get transaction by hash - continuing",
				"waitHash", pendingTx.WaitHash,
				"lookupHash", lookupHash.Hex(),
				"error", err)
			continue
		}

		txDataJSON, err := json.Marshal(txData)
		if err != nil {
			errorCount++
			log.Errorw("Failed to marshal transaction data - continuing",
				"waitHash", pendingTx.WaitHash,
				"lookupHash", lookupHash.Hex(),
				"error", err)
			continue
		}

		receiptJSON, err := json.Marshal(receipt)
		if err != nil {
			errorCount++
			log.Errorw("Failed to marshal receipt data - continuing",
				"waitHash", pendingTx.WaitHash,
				"lookupHash", lookupHash.Hex(),
				"error", err)
			continue
		}

		txSuccess := receipt.Status == 1

		log.Infow("Updating transaction to confirmed",
			"waitHash", pendingTx.WaitHash,
			"lookupHash", lookupHash.Hex(),
			"success", txSuccess,
			"blockNumber", receipt.BlockNumber,
			"confirmations", confirmations)

		// Update the database
		err = mw.txMgr.UpdateToConfirmed(ctx,
			pendingTx.WaitHash,
			receipt.BlockNumber.Int64(),
			receipt.TxHash.Hex(),
			txDataJSON,
			receiptJSON,
			txSuccess,
		)
		if err != nil {
			errorCount++
			log.Errorw("Failed to update message wait - continuing",
				"waitHash", pendingTx.WaitHash,
				"lookupHash", lookupHash.Hex(),
				"error", err)
			continue
		}
		if !txSuccess {
			notifyEthTxFailed(ctx)
		}

		confirmed++
		log.Infow("Successfully confirmed transaction", "waitHash", pendingTx.WaitHash, "lookupHash", lookupHash.Hex())

		processDuration := time.Since(processStart)
		if processDuration > 5*time.Second {
			log.Warnw("Transaction processing took longer than expected",
				"waitHash", pendingTx.WaitHash,
				"lookupHash", lookupHash.Hex(),
				"duration", processDuration)
		}
	}

	log.Debugw("MessageWatcherEth update completed",
		"processed", processed,
		"confirmed", confirmed,
		"stillPending", stillPending,
		"waitingConfirmations", waitingConfirmations,
		"errors", errorCount,
		"total", len(pendingTxs))

	// After confirming pending waits, re-check recent sends for shallow reorgs and
	// put the same signed bytes back when the receipt disappeared.
	mw.republishDroppedEthTxs(ctx, bestBlockNumber.Int64())
}

func (mw *MessageWatcherEth) Stop(ctx context.Context) error {
	close(mw.stopping)
	select {
	case <-mw.stopped:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func (mw *MessageWatcherEth) processHeadChange(ctx context.Context, revert, apply *types2.TipSet) error {
	if apply != nil {
		height := apply.Height()
		mw.bestBlockNumber.Store(big.NewInt(int64(height)))
		log.Debugw("Head change received", "newHeight", height)
		select {
		case mw.updateCh <- struct{}{}:
			log.Debugw("Update triggered by head change", "height", height)
		default:
			log.Debugw("Update channel full, skipping", "height", height)
		}
	}
	return nil
}
