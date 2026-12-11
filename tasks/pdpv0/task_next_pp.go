package pdpv0

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/alertmanager/curioalerting"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/lib/promise"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/tasks/message"
	"github.com/filecoin-project/curio/tasks/tasknames"

	chainTypes "github.com/filecoin-project/lotus/chain/types"
)

const alertNameNextPP = "NextProvingPeriod"

type NextProvingPeriodTask struct {
	db        *harmonydb.DB
	ethClient ethchain.EthClient
	sender    *message.SenderETH

	fil NextProvingPeriodTaskChainApi

	al curioalerting.AlertingInterface

	addFunc promise.Promise[harmonytask.AddTaskFunc]
}

type NextProvingPeriodTaskChainApi interface {
	ChainHead(context.Context) (*chainTypes.TipSet, error)
}

func NewNextProvingPeriodTask(db *harmonydb.DB, ethClient ethchain.EthClient, fil NextProvingPeriodTaskChainApi, w *Watcher, sender *message.SenderETH) *NextProvingPeriodTask {
	n := &NextProvingPeriodTask{
		db:        db,
		ethClient: ethClient,
		sender:    sender,
		fil:       fil,
		al:        w.al,
	}
	verifier, err := contract.NewPDPVerifier(contract.ContractAddresses().PDPVerifier, ethClient)
	if err != nil {
		panic(err)
	}

	_ = w.AddWatcher(func(ctx context.Context, db *harmonydb.DB, ethClient ethchain.EthClient, al curioalerting.AlertingInterface, revert, apply *chainTypes.TipSet) {
		if apply == nil {
			return
		}

		// Now query the db for data sets needing nextProvingPeriod
		var toCallNext []struct {
			DataSetId int64 `db:"id"`
		}

		currentHeight := apply.Height()
		supported, err := contract.SupportsPieceDeletionProcessing(ctx, verifier)
		if err != nil {
			return
		}

		// NextProvingPeriod should only schedule based on deletion drains rows after
		// the pdp verifier has been upgraded.  Until then no rows will ever be processed
		// or removed from pdpv0_deletion_drains.
		// TODO: remove this logic after upgrade -- https://github.com/filecoin-project/curio/issues/1455
		if supported {
			err = db.Select(ctx, &toCallNext, `
					SELECT id
					FROM pdp_data_sets
					WHERE challenge_request_task_id IS NULL
					AND (prove_at_epoch + challenge_window) <= $1
					AND unrecoverable_proving_failure_epoch IS NULL
					AND (proving_retry_epoch IS NULL OR proving_retry_epoch <= $1)
					AND NOT EXISTS (
						SELECT 1
						FROM pdpv0_deletion_drain d
						WHERE d.data_set = pdp_data_sets.id
					)
					`, currentHeight)
		} else {
			err = db.Select(ctx, &toCallNext, `
			SELECT id
			FROM pdp_data_sets
			WHERE challenge_request_task_id IS NULL
			AND (prove_at_epoch + challenge_window) <= $1
			AND unrecoverable_proving_failure_epoch IS NULL
			AND (proving_retry_epoch IS NULL OR proving_retry_epoch <= $1)
			`, currentHeight)
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			_ = al.EmitEvent(ctx, curioalerting.AlertEvent{
				System:    alertType,
				Subsystem: alertNameNextPP,
				Message:   fmt.Sprintf("failed to select data sets needing nextProvingPeriod: %s", err),
			})
			return
		}

		for _, ps := range toCallNext {
			dataSetID := ps.DataSetId
			height := int64(currentHeight)
			n.addFunc.Val(ctx)(func(id harmonytask.TaskID, tx *harmonydb.Tx) (shouldCommit bool, seriousError error) {
				claimed, err := claimDatasetProvingPeriodTask(tx, id, dataSetID, height)
				if err != nil {
					return false, err
				}
				return claimed, nil
			})
		}
	}, WatcherOrderProving)

	return n
}

func (n *NextProvingPeriodTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {

	// Select the data set where challenge_request_task_id = taskID
	var dataSetId int64
	var provingRetryEpoch sql.NullInt64

	err = n.db.QueryRow(ctx, `
        SELECT id, proving_retry_epoch
        FROM pdp_data_sets
        WHERE challenge_request_task_id = $1 AND prove_at_epoch IS NOT NULL
    `, taskID).Scan(&dataSetId, &provingRetryEpoch)
	if errors.Is(err, pgx.ErrNoRows) {
		// No matching data set, task is done (something weird happened, and e.g another task was spawned in place of this one)
		return true, nil
	}
	if err != nil {
		return false, xerrors.Errorf("failed to query pdp_data_sets: %w", err)
	}

	defer func() {
		if err != nil {
			log.Errorw("Next challange window scheduling failed", "dataSetId", dataSetId, "error", err)
			err = fmt.Errorf("failed to set up next proving period for dataset %d: %w", dataSetId, err)
		}
	}()

	// Preflight handlers need the current height when a contract lookup proves
	// the dataset is already terminal. A task recovered during the recheck
	// cooldown finishes before any contract read.
	ts, err := n.fil.ChainHead(ctx)
	if err != nil {
		return false, xerrors.Errorf("failed to get chain head: %w", err)
	}
	currentHeight := int64(ts.Height())
	if provingPeriodRecheckCooling(provingRetryEpoch, currentHeight) {
		log.Infow("Skipping next proving period scheduling during recheck cooldown",
			"dataSetId", dataSetId, "height", currentHeight, "retryEpoch", provingRetryEpoch.Int64)
		return true, nil
	}

	// Get the listener address for this data set from the PDPVerifier contract
	pdpVerifier, err := contract.NewPDPVerifier(contract.ContractAddresses().PDPVerifier, n.ethClient)
	if err != nil {
		return false, xerrors.Errorf("failed to instantiate PDPVerifier contract: %w", err)
	}

	listenerAddr, err := pdpVerifier.GetDataSetListener(contract.EthCallOpts(ctx), big.NewInt(dataSetId))
	if err != nil {
		return n.handleNextProvingPeriodPreflightError(ctx, dataSetId, currentHeight, xerrors.Errorf("failed to get listener address for data set %d: %w", dataSetId, err))
	}

	// Get the proving schedule from the listener (handles view contract indirection)
	provingSchedule, err := contract.GetProvingScheduleFromListener(ctx, listenerAddr, n.ethClient)
	if err != nil {
		return n.handleNextProvingPeriodPreflightError(ctx, dataSetId, currentHeight, xerrors.Errorf("failed to get proving schedule from listener: %w", err))
	}

	// In case of contract migration update db schema with latest proving schedule
	challengeWindow, err := n.refreshProvingPeriod(ctx, dataSetId, provingSchedule)
	if err != nil {
		return n.handleNextProvingPeriodPreflightError(ctx, dataSetId, currentHeight, xerrors.Errorf("failed to refresh proving period: %w", err))
	}

	windowStartBig, err := provingSchedule.NextPDPChallengeWindowStart(contract.EthCallOpts(ctx), big.NewInt(dataSetId))
	if err != nil {
		return n.handleNextProvingPeriodPreflightError(ctx, dataSetId, currentHeight, xerrors.Errorf("failed to get next challenge window start: %w", err))
	}
	if windowStartBig == nil || !windowStartBig.IsInt64() {
		return false, xerrors.Errorf("next challenge window start %v does not fit in int64 for data set %d", windowStartBig, dataSetId)
	}
	windowStart := windowStartBig.Int64()

	challengeFinalityBig, err := pdpVerifier.GetChallengeFinality(contract.EthCallOpts(ctx))
	if err != nil {
		return n.handleNextProvingPeriodPreflightError(ctx, dataSetId, currentHeight, xerrors.Errorf("failed to get challenge finality: %w", err))
	}
	if challengeFinalityBig == nil || !challengeFinalityBig.IsInt64() {
		return false, xerrors.Errorf("challenge finality %v does not fit in int64", challengeFinalityBig)
	}

	inactivityWindowBig, err := pdpVerifier.INACTIVITYWINDOW(contract.EthCallOpts(ctx))
	if err != nil {
		return n.handleNextProvingPeriodPreflightError(ctx, dataSetId, currentHeight, xerrors.Errorf("failed to get inactivity window: %w", err))
	}
	if inactivityWindowBig == nil || !inactivityWindowBig.IsInt64() {
		return false, xerrors.Errorf("inactivity window %v does not fit in int64", inactivityWindowBig)
	}
	// PDPVerifier MAX_FINALITY is INACTIVITY_WINDOW/2. A challenge epoch farther
	// ahead than that reverts ExcessiveChallengeDelay until the chain catches up.
	maxFinality := inactivityWindowBig.Int64() / 2

	choice := selectNextProvingPeriodChallengeEpoch(currentHeight, windowStart, challengeWindow, challengeFinalityBig.Int64(), maxFinality)
	timing := nextProvingPeriodTiming{
		WindowStart:     windowStart,
		ChallengeWindow: challengeWindow,
		MaxFinality:     maxFinality,
		Valid:           true,
	}
	if !choice.Send {
		if err := deferNextProvingPeriodUntil(ctx, n.db, dataSetId, choice.RetryAtEpoch); err != nil {
			return false, err
		}
		if windowStart > currentHeight+maxFinality {
			log.Infow("Waiting until the challenge window start is within max finality",
				"dataSetId", dataSetId, "height", currentHeight, "windowStart", windowStart,
				"maxFinality", maxFinality, "retryEpoch", choice.RetryAtEpoch)
		} else {
			// The listener window start is already inside PDPVerifier's finality
			// band or behind the current height, so there is no legal challenge
			// epoch until the next period opens.
			log.Infow("Waiting for next proving period; challenge window start is too close or past",
				"dataSetId", dataSetId, "height", currentHeight, "windowStart", windowStart,
				"challengeWindow", challengeWindow, "challengeFinality", challengeFinalityBig.Int64(),
				"retryEpoch", choice.RetryAtEpoch)
		}
		return true, nil
	}
	next_prove_at := big.NewInt(choice.ChallengeEpoch)

	// Instantiate the PDPVerifier contract
	pdpContracts := contract.ContractAddresses()
	pdpVerifierAddress := pdpContracts.PDPVerifier

	// Prepare the transaction data
	abiData, err := contract.PDPVerifierMetaData.GetAbi()
	if err != nil {
		return false, xerrors.Errorf("failed to get PDPVerifier ABI: %w", err)
	}

	data, err := abiData.Pack("nextProvingPeriod", big.NewInt(dataSetId), next_prove_at, []byte{})
	if err != nil {
		return false, xerrors.Errorf("failed to pack data: %w", err)
	}

	// Prepare the transaction
	txEth := types.NewTransaction(
		0,                  // nonce (will be set by sender)
		pdpVerifierAddress, // to
		big.NewInt(0),      // value
		0,                  // gasLimit (to be estimated)
		nil,                // gasPrice (to be set by sender)
		data,               // data
	)

	if !stillOwned() {
		// Task was abandoned, don't send the transaction
		return false, nil
	}

	// The data set records the worker from creation time. After a worker change
	// only the current registry worker may call nextProvingPeriod.
	fromAddress, err := getPDPOwner(ctx, n.db)
	if err != nil {
		return false, xerrors.Errorf("failed to get pdp sender: %w", err)
	}

	// Send the transaction
	reason := "pdp-proving-period"
	txHash, sendErr := n.sender.Send(ctx, fromAddress, txEth, reason)
	if sendErr != nil {
		if err := handleNextProvingPeriodSendFailure(ctx, n.db, provingSchedule, timing, n.al, alertNameNextPP, dataSetId, currentHeight, sendErr); err != nil {
			return false, err
		}
		return true, nil
	}

	// Update the database in a transaction
	_, err = n.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		// Update pdp_data_sets
		affected, err := tx.Exec(`
            UPDATE pdp_data_sets
            SET challenge_request_msg_hash = $1,
                prev_challenge_request_epoch = $2,
				prove_at_epoch = $3,
				pp_reconcile_needed = TRUE,
				proving_retry_epoch = NULL
            WHERE id = $4
        `, txHash.Hex(), ts.Height(), next_prove_at.Uint64(), dataSetId)
		if err != nil {
			return false, xerrors.Errorf("failed to update pdp_data_sets: %w", err)
		}
		if affected == 0 {
			return false, xerrors.Errorf("pdp_data_sets update affected 0 rows")
		}

		// Insert into message_waits_eth
		_, err = tx.Exec(`
            INSERT INTO message_waits_eth (signed_tx_hash, tx_status)
            VALUES ($1, 'pending') ON CONFLICT DO NOTHING
        `, txHash.Hex())
		if err != nil {
			return false, xerrors.Errorf("failed to insert into message_waits_eth: %w", err)
		}

		return true, nil
	})
	if err != nil {
		return false, xerrors.Errorf("failed to perform database transaction: %w", err)
	}

	// Task completed successfully
	log.Infow("Next challenge window scheduled", "epoch", next_prove_at, "dataSetId", dataSetId)

	return true, nil
}

// Note: this function needs revisiting if we are ever *shrinking* proving period or challenge window values.
// It returns the listener challenge window size used for nextPP epoch selection.
func (n *NextProvingPeriodTask) refreshProvingPeriod(ctx context.Context, dataSetId int64, provingSchedule *contract.IPDPProvingSchedule) (challengeWindow int64, err error) {
	config, err := provingSchedule.GetPDPConfig(contract.EthCallOpts(ctx))
	if err != nil {
		return 0, xerrors.Errorf("failed to GetPDPConfig: %w", err)
	}
	if config.ChallengeWindow == nil || !config.ChallengeWindow.IsInt64() {
		return 0, xerrors.Errorf("challenge window %v does not fit in int64 for data set %d", config.ChallengeWindow, dataSetId)
	}
	challengeWindow = config.ChallengeWindow.Int64()

	_, err = n.db.Exec(ctx, `UPDATE pdp_data_sets
								SET proving_period = $1,
									challenge_window = $2
								WHERE id = $3
								  AND (proving_period IS DISTINCT FROM $1 OR challenge_window IS DISTINCT FROM $2)`, config.MaxProvingPeriod, uint64(challengeWindow), dataSetId)
	if err != nil {
		return 0, err
	}
	return challengeWindow, nil
}

// deferNextProvingPeriodUntil parks a dataset until retryEpoch without alerting.
// The caller decided the current challenge window cannot be used for nextPP.
func deferNextProvingPeriodUntil(ctx context.Context, db *harmonydb.DB, dataSetId int64, retryEpoch int64) error {
	committed, err := db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
		if err := deferDatasetProvingRecheckUntil(tx, dataSetId, retryEpoch); err != nil {
			return false, err
		}
		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		return xerrors.Errorf("failed to defer next proving period: %w", err)
	}
	if !committed {
		return xerrors.Errorf("failed to commit next proving period deferral")
	}
	return nil
}

func (n *NextProvingPeriodTask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (n *NextProvingPeriodTask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Name:          tasknames.PDPv0_ProvPeriod,
		TimeSensitive: true,
		MayFollow:     []string{tasknames.PDPv0_Prove},
		Cost: resources.Resources{
			Cpu: 0,
			Gpu: 0,
			Ram: 1 << 20,
		},
		MaxFailures: 3, // Set retry limit to 3 attempts
		RetryWait:   taskhelp.RetryWaitExp(5 * time.Second),
		Max:         taskhelp.Max(16),
	}
}

func (n *NextProvingPeriodTask) Adder(taskFunc harmonytask.AddTaskFunc) {
	n.addFunc.Set(taskFunc)
}

var _ = harmonytask.Reg(&NextProvingPeriodTask{})

// resetDatasetToInitPP resets a dataset so that InitProvingPeriodTask picks it up.
// This is only appropriate for datasets whose on-chain proving period was never
// initialized (e.g. ProvingPeriodNotInitialized error from the contract). InitPP
// computes a fresh challenge window from config.InitChallengeWindowStart, which is
// only valid for first-time initialization.
func resetDatasetToInitPP(ctx context.Context, db *harmonydb.DB, dataSetId int64) error {
	log.Infow("resetting dataset to init proving period state", "dataSetId", dataSetId)
	_, err := db.Exec(ctx, `
		UPDATE pdp_data_sets
		SET challenge_request_msg_hash = NULL,
			prove_at_epoch = NULL,
			init_ready = TRUE,
			prev_challenge_request_epoch = NULL,
			proving_retry_epoch = NULL
		WHERE id = $1
	`, dataSetId)
	if err != nil {
		return xerrors.Errorf("failed to reset dataset to init state: %w", err)
	}
	return nil
}

// disableProvingForEmptyDataset clears the local proving schedule for datasets
// that cannot start another proving period because PDPVerifier has no leaves to
// challenge. New piece-addition flow is responsible for setting init_ready back
// to true when the dataset has proving work again.
func disableProvingForEmptyDataset(tx *harmonydb.Tx, dataSetId int64) error {
	_, err := tx.Exec(`
		UPDATE pdp_data_sets
		SET challenge_request_msg_hash = NULL,
			prove_at_epoch = NULL,
			init_ready = FALSE,
			prev_challenge_request_epoch = NULL,
			proving_retry_epoch = NULL
		WHERE id = $1
	`, dataSetId)
	if err != nil {
		return xerrors.Errorf("failed to disable proving: %w", err)
	}
	return nil
}

var getProvingScheduleNextChallengeWindowStart = func(ctx context.Context, provingSchedule *contract.IPDPProvingSchedule, dataSetId int64) (*big.Int, error) {
	if provingSchedule == nil {
		return nil, xerrors.Errorf("proving schedule is nil for data set %d", dataSetId)
	}

	challengeEpoch, err := provingSchedule.NextPDPChallengeWindowStart(contract.EthCallOpts(ctx), big.NewInt(dataSetId))
	if err != nil {
		return nil, xerrors.Errorf("failed to get next challenge window start: %w", err)
	}
	return challengeEpoch, nil
}

// skipCurrentOnChainProvingPeriod reconciles a dataset when initPP/nextPP learns
// that the contract has already scheduled the next challenge period.
//
// How: read the listener-derived proving schedule's authoritative next challenge
// epoch, clear the local challenge_request_msg_hash so the prove watcher cannot
// submit for this period, and store that on-chain epoch in prove_at_epoch. The
// nextPP watcher already schedules the following period after
// prove_at_epoch+challenge_window, so this leaves Curio in the normal path for
// the next period without inventing local message_waits_eth state.
//
// Why dropping this period is better: Curio proves only after its own
// challenge_request_msg_hash has a successful message_waits_eth row. If that
// local confirmation is missing, fabricating a hash/wait row would make Curio
// prove against state it did not confirm. Retrying initPP/nextPP can also loop
// on an already-applied period transition. Skipping one already-scheduled period
// avoids both cases and lets the existing scheduler recover at the next window.
func skipCurrentOnChainProvingPeriod(ctx context.Context, tx *harmonydb.Tx, provingSchedule *contract.IPDPProvingSchedule, dataSetId int64, currentHeight int64) error {
	challengeEpoch, err := getProvingScheduleNextChallengeWindowStart(ctx, provingSchedule, dataSetId)
	if err != nil {
		return err
	}
	if challengeEpoch == nil {
		return xerrors.Errorf("next challenge epoch is nil for data set %d", dataSetId)
	}
	if challengeEpoch.Sign() == 0 {
		return xerrors.Errorf("data set %d has no scheduled challenge epoch on-chain", dataSetId)
	}
	if !challengeEpoch.IsInt64() {
		return xerrors.Errorf("next challenge epoch %s does not fit in int64 for data set %d", challengeEpoch.String(), dataSetId)
	}

	// prev_challenge_request_epoch normally records the epoch where Curio sent
	// initPP/nextPP. In this recovery path that exact send epoch is not useful,
	// because the local challenge_request_msg_hash is intentionally dropped; use
	// the reconciliation height as a marker while prove_at_epoch drives scheduling.
	affected, err := tx.Exec(`
		UPDATE pdp_data_sets
		SET challenge_request_msg_hash = NULL,
			prev_challenge_request_epoch = $2,
			prove_at_epoch = $3,
			proving_retry_epoch = NULL
		WHERE id = $1
		  AND unrecoverable_proving_failure_epoch IS NULL
	`, dataSetId, currentHeight, challengeEpoch.Int64())
	if err != nil {
		return xerrors.Errorf("failed to skip current proving period: %w", err)
	}
	if affected != 1 {
		return xerrors.Errorf("expected to skip current proving period for 1 data set, updated %d", affected)
	}

	return nil
}

// handleNextProvingPeriodPreflightError classifies a nextPP preflight read
// failure. The caller has the dataset id, the current chain height, and a
// non-nil error from a contract read made before the transaction is sent.
func (n *NextProvingPeriodTask) handleNextProvingPeriodPreflightError(ctx context.Context, dataSetId int64, currentHeight int64, err error) (bool, error) {
	return handleProvingPeriodPreflightError(ctx, n.db, n.al, alertNameNextPP, dataSetId, currentHeight, err)
}

// handleProvingPeriodPreflightError classifies a failed contract read that
// initPP or nextPP made before sending its transaction. err is non-nil. A
// contract revert is deferred for a day; a non-revert is returned so Harmony
// can retry the task.
func handleProvingPeriodPreflightError(ctx context.Context, db *harmonydb.DB, al curioalerting.AlertingInterface, alertSubsystem string, dataSetId int64, currentHeight int64, err error) (bool, error) {
	switch {
	case IsUnrecoverableError(err), IsPDPVerifierDataSetNotFound(err):
		var alert bool
		committed, handleErr := db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			alert, err = markDatasetProvingUnrecoverable(tx, dataSetId, currentHeight)
			if err != nil {
				return false, err
			}
			return true, nil
		}, harmonydb.OptionRetry())
		if handleErr != nil {
			return false, xerrors.Errorf("failed to handle terminal proving period preflight error: %w", handleErr)
		}
		if !committed {
			return false, xerrors.Errorf("failed to commit terminal proving period preflight error handling")
		}
		if alert {
			emitProvingStoppedAlert(al, alertSubsystem, dataSetId)
		}
		log.Warnw("Terminal proving period preflight error, stopping proving attempts",
			"dataSetId", dataSetId, "height", currentHeight, "error", err)
		return true, nil
	case IsProvingPeriodNotInitializedError(err):
		if err := resetDatasetToInitPP(ctx, db, dataSetId); err != nil {
			return false, xerrors.Errorf("failed to reset dataset to init proving period state: %w", err)
		}
		return true, nil
	case IsUnexpectedProvingInvariantError(err), IsContractRevert(err):
		// A contract revert here cannot be repaired by repeating the task now.
		// Defer this dataset for a day and finish so other datasets keep their
		// proving-period slots. The watcher tries it again after that.
		if deferErr := deferProvingPeriodRecheck(ctx, db, al, alertSubsystem, dataSetId, currentHeight, err); deferErr != nil {
			return false, deferErr
		}
		return true, nil
	default:
		return false, err
	}
}

// deferProvingPeriodRecheck records a preflight contract revert and delays the
// next scheduling attempt. The caller has a database, a chain height, and a
// non-nil revert from a read that runs before the proving-period transaction
// is sent.
func deferProvingPeriodRecheck(ctx context.Context, db *harmonydb.DB, al curioalerting.AlertingInterface, alertSubsystem string, dataSetId int64, currentHeight int64, revertErr error) error {
	committed, err := db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
		if err := deferDatasetProvingRecheck(tx, dataSetId, currentHeight); err != nil {
			return false, err
		}
		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		return xerrors.Errorf("failed to defer dataset proving recheck: %w", err)
	}
	if !committed {
		return xerrors.Errorf("failed to commit dataset proving recheck")
	}
	emitProvingSendErrorAlert(al, alertSubsystem, dataSetId, revertErr)
	log.Warnw("Deferring dataset proving recheck after a contract revert",
		"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight, "retryEpoch", currentHeight+provingRecheckDelayEpochs, "error", revertErr)
	return nil
}

// handleNextProvingPeriodSendFailure handles a failed send and emits its alert after the transaction.
// A send-error alert is emitted even on rollback; a proving-stopped alert only once the mark is
// committed. timing is Valid for nextPP (catch-up defer) and empty for initPP. sendErr must be non-nil.
func handleNextProvingPeriodSendFailure(ctx context.Context, db *harmonydb.DB, provingSchedule *contract.IPDPProvingSchedule, timing nextProvingPeriodTiming, al curioalerting.AlertingInterface, alertSubsystem string, dataSetId int64, currentHeight int64, sendErr error) error {
	var alert provingAlert
	comm, err := db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
		var handleErr error
		alert, handleErr = handleNextProvingPeriodSendError(ctx, tx, provingSchedule, timing, alertSubsystem, dataSetId, currentHeight, sendErr)
		if handleErr != nil {
			return false, xerrors.Errorf("failed to handle proving send error: %w", handleErr)
		}
		return true, nil
	}, harmonydb.OptionRetry())
	switch {
	case alert == provingAlertSendError:
		emitProvingSendErrorAlert(al, alertSubsystem, dataSetId, sendErr)
	case alert == provingAlertProvingStopped && err == nil && comm:
		emitProvingStoppedAlert(al, alertSubsystem, dataSetId)
	}
	if err != nil {
		return xerrors.Errorf("failed to send transaction: %w", err)
	}
	if !comm {
		return xerrors.Errorf("failed to commit transaction")
	}
	return nil
}

// handleNextProvingPeriodSendError applies the state change for a failed initPP/nextPP send inside tx and
// reports which alert the failure needs. timing.Valid means the caller still has the listener window
// used for this nextPP attempt.
func handleNextProvingPeriodSendError(ctx context.Context, tx *harmonydb.Tx, provingSchedule *contract.IPDPProvingSchedule, timing nextProvingPeriodTiming, alertSubsystem string, dataSetId int64, currentHeight int64, sendErr error) (alert provingAlert, err error) {
	switch {
	case IsPendingPieceDeletionsError(sendErr):
		// PDPVerifier will not roll over while scheduled removals remain. This
		// is recoverable and expected whenever a drain has not finished: make
		// sure the data set is queued for draining and retry the task. It must
		// not reach disableProvingForEmptyDataset or any terminal path.
		if err := enqueueDeletionDrain(tx, dataSetId); err != nil {
			return provingAlertNone, err
		}
		log.Warnw("Proving period scheduling blocked by pending piece deletions; draining first",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight, "error", sendErr)
		return provingAlertNone, nil
	case IsInsufficientChallengeDelayError(sendErr):
		// The epoch was closer than PDPVerifier's challenge finality. initPP
		// reads InitChallengeWindowStart on every attempt, and nextPP re-reads
		// the listener window, so retry the task and recompute. Resending this
		// same epoch cannot succeed: the delay only shrinks.
		log.Warnw("Retrying proving period scheduling after insufficient challenge delay",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight, "error", sendErr)
		return provingAlertSendError, sendErr
	case IsExcessiveChallengeDelayError(sendErr):
		// The epoch is already behind this height, or farther ahead than
		// MAX_FINALITY. nextPP waits until the window start is legal, which is
		// the next period when the window is already closed and
		// windowStart-MAX_FINALITY when it is only too far ahead. initPP has
		// no listener window and parks for a day instead.
		if retryAt, ok := challengeDelayRetryEpoch(timing, currentHeight); ok {
			if err := deferDatasetProvingRecheckUntil(tx, dataSetId, retryAt); err != nil {
				return provingAlertNone, err
			}
			log.Infow("Deferring proving period scheduling after an excessive challenge delay",
				"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight,
				"windowStart", timing.WindowStart, "challengeWindow", timing.ChallengeWindow,
				"maxFinality", timing.MaxFinality, "retryEpoch", retryAt, "error", sendErr)
			return provingAlertNone, nil
		}
		if err := deferDatasetProvingRecheck(tx, dataSetId, currentHeight); err != nil {
			return provingAlertNone, err
		}
		log.Warnw("Deferring proving period scheduling after a challenge-delay revert",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight,
			"retryEpoch", currentHeight+provingRecheckDelayEpochs, "error", sendErr)
		return provingAlertSendError, nil
	case IsUnrecoverableError(sendErr):
		// FWSS payment/dataset state says proving cannot recover. Mark local
		// state terminal instead of retrying.
		needsAlert, err := markDatasetProvingUnrecoverable(tx, dataSetId, currentHeight)
		if err != nil {
			return provingAlertNone, err
		}
		log.Warnw("Dataset unrecoverable, stopping proving period scheduling",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "error", sendErr)
		if needsAlert {
			return provingAlertProvingStopped, nil
		}
		return provingAlertNone, nil
	case IsLockupNotSettledRateChangeNotAllowedError(sendErr):
		// FilecoinPay refused this dataset's rate change because the payer
		// account lockup is not settled through the current epoch. A deposit
		// that covers the catch-up lets the same call succeed, so defer and
		// retry.
		if err := deferDatasetProvingRecheck(tx, dataSetId, currentHeight); err != nil {
			return provingAlertNone, err
		}
		log.Warnw("Deferring proving period scheduling until the payer lockup can settle",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight, "retryEpoch", currentHeight+provingRecheckDelayEpochs, "error", sendErr)
		return provingAlertSendError, nil
	case IsNextProvingPeriodAlreadyCalledError(sendErr):
		// The chain has already advanced the proving period, but Curio cannot
		// safely prove it without its own confirmed challenge request message.
		// Reconcile local schedule state from chain and complete this task so
		// the nextPP watcher can pick up after this proving window closes.
		log.Warnw("Proving period scheduling hit an already-applied period transition",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight, "error", sendErr)
		if err := skipCurrentOnChainProvingPeriod(ctx, tx, provingSchedule, dataSetId, currentHeight); err != nil {
			return provingAlertNone, xerrors.Errorf("failed to skip current on-chain proving period: %w", err)
		}
		return provingAlertNone, nil
	case IsNextProvingPeriodEmptyDatasetError(sendErr):
		// PDPVerifier cannot start a new proving period without leaves. Disable
		// local proving until a later piece-addition path makes the dataset
		// eligible again.
		if err := disableProvingForEmptyDataset(tx, dataSetId); err != nil {
			return provingAlertNone, err
		}
		log.Warnw("Stopping proving period scheduling for empty dataset",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight, "error", sendErr)
		return provingAlertNone, nil
	case IsRefreshProvingStateError(sendErr):
		// The selected challenge epoch is no longer valid. Retry the task so it
		// recomputes the proving schedule from chain/listener state.
		return provingAlertNone, sendErr
	case IsOperatorAttentionProvingError(sendErr):
		// The local worker key is not the authorized on-chain worker. Defer this
		// dataset so it does not occupy a proving slot, and alert so the operator
		// can sign a worker change or import the current worker key.
		if err := deferDatasetProvingRecheck(tx, dataSetId, currentHeight); err != nil {
			return provingAlertNone, err
		}
		log.Warnw("Deferring proving period scheduling until the on-chain worker matches the local key",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight, "retryEpoch", currentHeight+provingRecheckDelayEpochs, "error", sendErr)
		return provingAlertSendError, nil
	case IsUnexpectedProvingInvariantError(sendErr), IsContractRevert(sendErr):
		// The proving-period call reverted for a reason Curio cannot repair by
		// running it again now. Defer this dataset for a day, alert, and
		// complete the task. The watcher retries after proving_retry_epoch.
		if err := deferDatasetProvingRecheck(tx, dataSetId, currentHeight); err != nil {
			return provingAlertNone, err
		}
		log.Warnw("Deferring dataset proving recheck after a contract revert",
			"dataSetId", dataSetId, "subsystem", alertSubsystem, "height", currentHeight, "retryEpoch", currentHeight+provingRecheckDelayEpochs, "error", sendErr)
		return provingAlertSendError, nil
	default:
		// Non-contract send failures are transport/sender/task errors.
		return provingAlertNone, sendErr
	}
}
