package pdpv0

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"golang.org/x/xerrors"

	"github.com/filecoin-project/go-state-types/builtin"

	"github.com/filecoin-project/curio/alertmanager/curioalerting"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
)

// provingRecheckDelayEpochs is how long init and next proving-period
// scheduling wait before trying a dataset again after an unrecognized
// contract revert. One Filecoin day, so a contract correction is picked up
// on the next pass.
const provingRecheckDelayEpochs int64 = builtin.EpochsInDay

type provingAlert int

const (
	provingAlertNone provingAlert = iota
	provingAlertSendError
	provingAlertProvingStopped
)

// markDatasetProvingUnrecoverable stops proving for a data set that can no
// longer be proven (for example after DataSetPaymentBeyondEndEpoch). When this
// call set the mark and no deletion of the data set is in progress, it records
// the data set in pdp_data_set_review and reports that the operator still has
// to be told.
func markDatasetProvingUnrecoverable(tx *harmonydb.Tx, dataSetId int64, currentHeight int64) (alert bool, err error) {
	marked, err := tx.Exec(`
		UPDATE pdp_data_sets
		SET unrecoverable_proving_failure_epoch = $2,
			init_ready = FALSE,
			prove_at_epoch = NULL,
			challenge_request_msg_hash = NULL,
			pp_reconcile_needed = FALSE
		WHERE id = $1 AND unrecoverable_proving_failure_epoch IS NULL
	`, dataSetId, currentHeight)
	if err != nil {
		return false, xerrors.Errorf("failed to mark dataset as unrecoverable: %w", err)
	}
	if marked == 0 {
		return false, nil
	}

	deleting, err := DeletionInProgress(tx, dataSetId)
	if err != nil {
		return false, err
	}
	if deleting {
		return false, nil
	}

	_, err = tx.Exec(`
		INSERT INTO pdp_data_set_review (data_set)
		VALUES ($1)
		ON CONFLICT (data_set) DO NOTHING
	`, dataSetId)
	if err != nil {
		return false, xerrors.Errorf("failed to record dataset for review: %w", err)
	}
	return true, nil
}

// claimDatasetProvingPeriodTask assigns taskID to one dataset. The caller is
// inside the task-creation transaction and has the chain height from the
// selection that queued this claim. The cooldown is checked again here because
// that selection runs outside the transaction: another node may already have
// deferred the dataset and finished, clearing the task reference.
func claimDatasetProvingPeriodTask(tx *harmonydb.Tx, taskID harmonytask.TaskID, dataSetId int64, currentHeight int64) (bool, error) {
	affected, err := tx.Exec(`
		UPDATE pdp_data_sets
		SET challenge_request_task_id = $1
		WHERE id = $2
		  AND challenge_request_task_id IS NULL
		  AND (proving_retry_epoch IS NULL OR proving_retry_epoch <= $3)
	`, taskID, dataSetId, currentHeight)
	if err != nil {
		return false, xerrors.Errorf("failed to claim dataset proving period task: %w", err)
	}
	return affected == 1, nil
}

// provingPeriodRecheckCooling reports whether a dataset must wait before
// another init or next proving-period attempt. retryEpoch is the dataset's
// proving_retry_epoch. A null epoch is not cooling.
func provingPeriodRecheckCooling(retryEpoch sql.NullInt64, currentHeight int64) bool {
	return retryEpoch.Valid && retryEpoch.Int64 > currentHeight
}

// nextProvingPeriodChallengeChoice is the result of
// selectNextProvingPeriodChallengeEpoch.
type nextProvingPeriodChallengeChoice struct {
	// Send is true when ChallengeEpoch can be passed to nextProvingPeriod now.
	Send bool
	// ChallengeEpoch is the listener window start when Send is true.
	ChallengeEpoch int64
	// RetryAtEpoch is the next height to try when Send is false. A window
	// start past max finality becomes legal at that height. A window start
	// already behind height, or inside the minimum finality band, waits until
	// the next proving period.
	RetryAtEpoch int64
}

// selectNextProvingPeriodChallengeEpoch decides whether nextProvingPeriod can
// use the listener's window start at height. windowStart is
// nextPDPChallengeWindowStart. challengeWindow and challengeFinality come from
// getPDPConfig and getChallengeFinality. maxFinality is PDPVerifier's
// MAX_FINALITY, INACTIVITY_WINDOW/2. The contract accepts a delay of at most
// that many epochs.
func selectNextProvingPeriodChallengeEpoch(height, windowStart, challengeWindow, challengeFinality, maxFinality int64) nextProvingPeriodChallengeChoice {
	if windowStart >= height+challengeFinality && windowStart <= height+maxFinality {
		return nextProvingPeriodChallengeChoice{
			Send:           true,
			ChallengeEpoch: windowStart,
		}
	}
	return nextProvingPeriodChallengeChoice{
		RetryAtEpoch: nextProvingPeriodRetryEpoch(height, windowStart, challengeWindow, maxFinality),
	}
}

// nextProvingPeriodTiming carries the listener window used for a nextPP send.
// Valid is false for initPP, which has no catch-up window and parks for a day
// instead. MaxFinality is PDPVerifier MAX_FINALITY.
type nextProvingPeriodTiming struct {
	WindowStart     int64
	ChallengeWindow int64
	MaxFinality     int64
	Valid           bool
}

// nextProvingPeriodRetryEpoch is the next height to try this listener window.
// The caller has the window and PDPVerifier's max finality. A window start
// farther than max finality is legal once the chain is within that limit
// (delayEpochs <= MAX_FINALITY). A window start already behind height, or
// inside the minimum finality band, has no legal epoch, so the next period
// opens at windowStart+challengeWindow+1.
func nextProvingPeriodRetryEpoch(height, windowStart, challengeWindow, maxFinality int64) int64 {
	if windowStart > height+maxFinality {
		return windowStart - maxFinality
	}
	return windowStart + challengeWindow + 1
}

// challengeDelayRetryEpoch returns when to retry a nextPP challenge-delay
// revert. timing.Valid means the caller still has the listener window.
func challengeDelayRetryEpoch(timing nextProvingPeriodTiming, height int64) (int64, bool) {
	if !timing.Valid {
		return 0, false
	}
	return nextProvingPeriodRetryEpoch(height, timing.WindowStart, timing.ChallengeWindow, timing.MaxFinality), true
}

// deferDatasetProvingRecheckUntil sets proving_retry_epoch to retryEpoch. The
// caller has a transaction and a retry height already computed from the
// proving schedule or a fixed day park. The proving schedule is left in place.
func deferDatasetProvingRecheckUntil(tx *harmonydb.Tx, dataSetId int64, retryEpoch int64) error {
	_, err := tx.Exec(`
		UPDATE pdp_data_sets
		SET proving_retry_epoch = $2
		WHERE id = $1
		  AND unrecoverable_proving_failure_epoch IS NULL
	`, dataSetId, retryEpoch)
	if err != nil {
		return xerrors.Errorf("failed to defer dataset proving recheck: %w", err)
	}
	return nil
}

// deferDatasetProvingRecheck delays init and next proving-period scheduling
// for one dataset by provingRecheckDelayEpochs. The caller has a transaction
// and a contract revert Curio cannot repair by repeating the task immediately.
// The proving schedule is left in place. A later successful schedule or an
// explicit reset clears proving_retry_epoch.
func deferDatasetProvingRecheck(tx *harmonydb.Tx, dataSetId int64, currentHeight int64) error {
	return deferDatasetProvingRecheckUntil(tx, dataSetId, currentHeight+provingRecheckDelayEpochs)
}

// challengeWindowRetryEpoch reports whether nextPP must wait for the current
// challenge window to close, and the first epoch to try again. The caller has
// the challenge epoch the listener returned, the head height, and the
// contracts' challenge finality and challenge window. PDPVerifier accepts a
// challenge epoch only when it is at least challengeFinality ahead.
func challengeWindowRetryEpoch(challengeEpoch, currentHeight, challengeFinality, challengeWindow int64) (retryEpoch int64, wait bool) {
	if challengeEpoch >= currentHeight+challengeFinality {
		return 0, false
	}
	retryEpoch = challengeEpoch + challengeWindow + 1
	if retryEpoch <= currentHeight {
		retryEpoch = currentHeight + 1
	}
	return retryEpoch, true
}

// deferDatasetProvingUntil delays next proving-period scheduling for one
// dataset until retryEpoch. The caller has a retry epoch after the current
// head. The proving schedule is left in place, and a later successful
// schedule clears proving_retry_epoch.
func deferDatasetProvingUntil(ctx context.Context, db *harmonydb.DB, dataSetId int64, retryEpoch int64) error {
	_, err := db.Exec(ctx, `
		UPDATE pdp_data_sets
		SET proving_retry_epoch = $2
		WHERE id = $1
		  AND unrecoverable_proving_failure_epoch IS NULL
	`, dataSetId, retryEpoch)
	if err != nil {
		return xerrors.Errorf("failed to defer dataset proving until epoch %d: %w", retryEpoch, err)
	}
	return nil
}

// emitProvingSendErrorAlert records a proving failure for a data set; err must be non-nil.
func emitProvingSendErrorAlert(al curioalerting.AlertingInterface, subsystem string, dataSetId int64, err error) {
	msg := err.Error()
	if IsOperatorAttentionProvingError(err) {
		msg = fmt.Sprintf(
			"PDP worker wallet mismatch for data set %d: local eth_keys role=pdp is not the authorized on-chain worker. Have the owner (payee) wallet sign a worker change in the Wallets page, or import the current worker key. Underlying error: %v",
			dataSetId, err,
		)
	}
	_ = al.EmitEvent(context.Background(), curioalerting.AlertEvent{
		System:    alertType,
		Subsystem: subsystem,
		Message:   msg,
		Context: map[string]string{
			curioalerting.CONTEXT_KEY_DATASET: strconv.FormatInt(dataSetId, 10),
		},
	})
}

// emitProvingStoppedAlert tells the operator that proving stopped for a data set.
func emitProvingStoppedAlert(al curioalerting.AlertingInterface, subsystem string, dataSetId int64) {
	_ = al.EmitEvent(context.Background(), curioalerting.AlertEvent{
		System:    alertType,
		Subsystem: subsystem,
		Message:   fmt.Sprintf("Proving stopped for dataset %d: its service ended or it was removed on chain. Curio will not delete it on its own.", dataSetId),
		Context: map[string]string{
			curioalerting.CONTEXT_KEY_DATASET: strconv.FormatInt(dataSetId, 10),
		},
	})
}
