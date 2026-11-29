package webrpc

import (
	"context"
	"database/sql"
	"math/big"
	"strings"
	"time"

	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/build"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/pdp/paymentstatus"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

const (
	DELETION_STATE_NONE        = "none"
	DELETION_STATE_IN_PROGRESS = "in_progress"

	DELETION_STEP_END_SERVICE      = "end_service"
	DELETION_STEP_SERVICE_PERIOD   = "service_period"
	DELETION_STEP_LAST_PAYMENT     = "last_payment"
	DELETION_STEP_DELETE_ON_CHAIN  = "delete_on_chain"
	DELETION_STEP_CLEANUP_ON_CHAIN = "cleanup_on_chain"

	DELETION_TX_PENDING   = "pending"
	DELETION_TX_CONFIRMED = "confirmed"
	DELETION_TX_FAILED    = "failed"
	DELETION_TX_REORGED   = "reorged"

	DELETION_REQUESTED_BY_CLIENT   = "client"
	DELETION_REQUESTED_BY_OPERATOR = "operator"

	// History text of an attempt harmonytask preempted.
	DELETION_ATTEMPT_PREEMPTED = "preempted"

	DELETION_CHAIN_TIMEOUT = 12 * time.Second
)

// DELETION_IN_PROGRESS_SQL matches pdp_delete_data_set rows, aliased dd, whose
// deletion is under way. paymentstatus uses the same condition.
const DELETION_IN_PROGRESS_SQL = `dd.terminated = FALSE AND (
		dd.client_requested_termination
		OR dd.operator_requested_deletion
		OR dd.after_delete_data_set
		OR dd.delete_data_set_task_id IS NOT NULL
	)`

const DELETION_ROW_SELECT_SQL = `
	SELECT dd.id,
	       dd.client_requested_termination,
	       dd.operator_requested_deletion,
	       dd.termination_requested_at,
	       dd.after_terminate_service,
	       dd.terminate_tx_hash,
	       dd.service_termination_epoch,
	       dd.deletion_allowed,
	       dd.after_delete_data_set,
	       dd.delete_tx_hash,
	       dd.cleanup_pieces_tx_hash,
	       dd.last_task_id
	FROM pdp_delete_data_set dd`

// PDPDataSetDeletionTx reports the hash that landed when the wait record has
// one, otherwise the first one sent. SentAt is the first broadcast.
type PDPDataSetDeletionTx struct {
	Hash   string     `json:"hash"`
	SentAt *time.Time `json:"sentAt,omitempty"`
	Status string     `json:"status,omitempty"`
}

type PDPDataSetDeletionEndService struct {
	// AlreadyEnded: the service was ended on chain without a Curio transaction.
	AlreadyEnded bool                  `json:"alreadyEnded"`
	Tx           *PDPDataSetDeletionTx `json:"tx,omitempty"`
}

type PDPDataSetDeletionServicePeriod struct {
	StartAt  *time.Time `json:"startAt,omitempty"`
	EndAt    *time.Time `json:"endAt,omitempty"`
	EndEpoch int64      `json:"endEpoch"`
}

type PDPDataSetDeletionLastPayment struct {
	Settled          bool   `json:"settled"`
	UnsettledSeconds *int64 `json:"unsettledSeconds,omitempty"`
}

type PDPDataSetDeletionDeleteOnChain struct {
	Tx *PDPDataSetDeletionTx `json:"tx,omitempty"`
}

type PDPDataSetDeletionCleanup struct {
	SlotsLeft *int64                `json:"slotsLeft,omitempty"`
	Tx        *PDPDataSetDeletionTx `json:"tx,omitempty"`
}

type PDPDataSetDeletionFailure struct {
	At     time.Time `json:"at"`
	Error  string    `json:"error"`
	TaskID int64     `json:"taskId"`
}

// PDPDataSetDeletion has only State set when no deletion is in progress.
type PDPDataSetDeletion struct {
	State         string                           `json:"state"`
	RequestedBy   string                           `json:"requestedBy,omitempty"`
	RequestedAt   *time.Time                       `json:"requestedAt,omitempty"`
	Step          string                           `json:"step,omitempty"`
	EndService    *PDPDataSetDeletionEndService    `json:"endService,omitempty"`
	ServicePeriod *PDPDataSetDeletionServicePeriod `json:"servicePeriod,omitempty"`
	LastPayment   *PDPDataSetDeletionLastPayment   `json:"lastPayment,omitempty"`
	DeleteOnChain *PDPDataSetDeletionDeleteOnChain `json:"deleteOnChain,omitempty"`
	Cleanup       *PDPDataSetDeletionCleanup       `json:"cleanup,omitempty"`
	Failure       *PDPDataSetDeletionFailure       `json:"failure,omitempty"`
	// Stalled: the transaction of the current step was removed by a chain
	// reorg. The pipeline does not send it again.
	Stalled bool `json:"stalled,omitempty"`
}

type PDPDataSetDeletionSummary struct {
	ID                  int64      `json:"id"`
	RequestedBy         string     `json:"requestedBy,omitempty"`
	RequestedAt         *time.Time `json:"requestedAt,omitempty"`
	Step                string     `json:"step"`
	Failing             bool       `json:"failing"`
	Stalled             bool       `json:"stalled"`
	ServicePeriodEndsAt *time.Time `json:"servicePeriodEndsAt,omitempty"`
	ObjectCount         int64      `json:"objectCount"`
	SizeBytes           int64      `json:"sizeBytes"`
}

type PDPDataSetDeletionsResult struct {
	Items []PDPDataSetDeletionSummary `json:"items"`
}

type deletionRow struct {
	ID                      int64          `db:"id"`
	ClientRequested         bool           `db:"client_requested_termination"`
	OperatorRequested       bool           `db:"operator_requested_deletion"`
	RequestedAt             sql.NullTime   `db:"termination_requested_at"`
	AfterTerminateService   bool           `db:"after_terminate_service"`
	TerminateTxHash         sql.NullString `db:"terminate_tx_hash"`
	ServiceTerminationEpoch sql.NullInt64  `db:"service_termination_epoch"`
	DeletionAllowed         bool           `db:"deletion_allowed"`
	AfterDeleteDataSet      bool           `db:"after_delete_data_set"`
	DeleteTxHash            sql.NullString `db:"delete_tx_hash"`
	CleanupTxHash           sql.NullString `db:"cleanup_pieces_tx_hash"`
	LastTaskID              sql.NullInt64  `db:"last_task_id"`
}

// deletionAttempt is the newest harmony_task_history row of a task.
type deletionAttempt struct {
	TaskID  int64     `db:"task_id"`
	Name    string    `db:"name"`
	Result  bool      `db:"result"`
	Err     string    `db:"err"`
	WorkEnd time.Time `db:"work_end"`
}

// deletionTxHash returns a pipeline hash column in the lowercase form the send
// and wait records are looked up by, "" when the column is empty.
func deletionTxHash(hash sql.NullString) string {
	if !hash.Valid {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(hash.String))
}

// deletionStep derives the step a pipeline row is at. head is the chain head
// epoch, 0 when it could not be read: a row whose service period cannot be
// compared with the head is then reported as still in it.
func deletionStep(row deletionRow, head int64) string {
	switch {
	case row.AfterDeleteDataSet && deletionTxHash(row.DeleteTxHash) == "":
		return DELETION_STEP_CLEANUP_ON_CHAIN
	case row.AfterDeleteDataSet:
		return DELETION_STEP_DELETE_ON_CHAIN
	case !row.AfterTerminateService || !row.ServiceTerminationEpoch.Valid:
		return DELETION_STEP_END_SERVICE
	case head > 0 && row.ServiceTerminationEpoch.Int64 > head:
		return DELETION_STEP_SERVICE_PERIOD
	case row.DeletionAllowed:
		return DELETION_STEP_DELETE_ON_CHAIN
	case head <= 0:
		return DELETION_STEP_SERVICE_PERIOD
	default:
		return DELETION_STEP_LAST_PAYMENT
	}
}

// deletionStepTask names the harmony task that carries out a step, "" for the
// steps that only wait.
func deletionStepTask(step string) string {
	switch step {
	case DELETION_STEP_END_SERVICE:
		return tasknames.PDPv0_TermFWSS
	case DELETION_STEP_DELETE_ON_CHAIN:
		return tasknames.PDPv0_DelDataSet
	case DELETION_STEP_CLEANUP_ON_CHAIN:
		return tasknames.PDPv0_Cleanup
	}
	return ""
}

// deletionStepTxHash returns the hash of the transaction the step is waiting
// on, "" when the step has sent nothing.
func deletionStepTxHash(row deletionRow, step string) string {
	switch step {
	case DELETION_STEP_END_SERVICE:
		return deletionTxHash(row.TerminateTxHash)
	case DELETION_STEP_DELETE_ON_CHAIN:
		return deletionTxHash(row.DeleteTxHash)
	case DELETION_STEP_CLEANUP_ON_CHAIN:
		return deletionTxHash(row.CleanupTxHash)
	}
	return ""
}

// deletionStepTx returns the transaction of the step a deletion is at, nil when
// that step has sent nothing.
func deletionStepTx(d *PDPDataSetDeletion) *PDPDataSetDeletionTx {
	switch d.Step {
	case DELETION_STEP_END_SERVICE:
		if d.EndService != nil {
			return d.EndService.Tx
		}
	case DELETION_STEP_DELETE_ON_CHAIN:
		if d.DeleteOnChain != nil {
			return d.DeleteOnChain.Tx
		}
	case DELETION_STEP_CLEANUP_ON_CHAIN:
		if d.Cleanup != nil {
			return d.Cleanup.Tx
		}
	}
	return nil
}

// deletionRequestedBy says who asked for the deletion, "" for a row in the
// delete stage that nobody asked for.
func deletionRequestedBy(row deletionRow) string {
	switch {
	case row.ClientRequested:
		return DELETION_REQUESTED_BY_CLIENT
	case row.OperatorRequested:
		return DELETION_REQUESTED_BY_OPERATOR
	}
	return ""
}

// deletionTxStatus maps a wait record to a transaction state, "" when there is
// no record. The watchers treat a failed record and a confirmed one without
// success alike, and so does this.
func deletionTxStatus(waitStatus sql.NullString, success sql.NullBool) string {
	if !waitStatus.Valid {
		return ""
	}
	switch waitStatus.String {
	case "pending":
		return DELETION_TX_PENDING
	case "reorged":
		return DELETION_TX_REORGED
	case "failed":
		return DELETION_TX_FAILED
	case "confirmed":
		if success.Valid && !success.Bool {
			return DELETION_TX_FAILED
		}
		return DELETION_TX_CONFIRMED
	}
	return ""
}

// deletionFailure reports the latest attempt of the step's task when it failed
// and the step has sent nothing since. attempt is the newest history row of the
// row's last scheduled task, nil when there is none; it may belong to an
// earlier step, which is not a failure of this one.
func deletionFailure(step string, attempt *deletionAttempt, txInFlight bool) *PDPDataSetDeletionFailure {
	if attempt == nil || attempt.Result || txInFlight {
		return nil
	}
	if task := deletionStepTask(step); task == "" || attempt.Name != task {
		return nil
	}
	reason := cleanHistoryErr(attempt.Err)
	if reason == DELETION_ATTEMPT_PREEMPTED {
		return nil
	}
	return &PDPDataSetDeletionFailure{At: attempt.WorkEnd, Error: reason, TaskID: attempt.TaskID}
}

// deletionLastPayment says whether the rail's final settlement is done or how
// much service time is still unsettled, nil when the snapshot shows neither.
func deletionLastPayment(snap paymentstatus.Snapshot) *PDPDataSetDeletionLastPayment {
	if snap.RailFinalized {
		return &PDPDataSetDeletionLastPayment{Settled: true}
	}
	if snap.SettledUpTo == nil || snap.RailEndEpoch == nil {
		return nil
	}
	gap := *snap.RailEndEpoch - *snap.SettledUpTo
	if gap <= 0 {
		return &PDPDataSetDeletionLastPayment{Settled: true}
	}
	unsettled := gap * int64(build.BlockDelaySecs)
	return &PDPDataSetDeletionLastPayment{UnsettledSeconds: &unsettled}
}

// PDPDataSetDeletion reports how far the deletion of a dataset has got.
func (a *WebRPC) PDPDataSetDeletion(ctx context.Context, id int64) (*PDPDataSetDeletion, error) {
	if id <= 0 {
		return nil, xerrors.Errorf("invalid dataset id")
	}
	return a.deletionProgress(ctx, id, a.chainHeadEpoch(ctx))
}

// deletionProgress builds the deletion progress of one dataset. head is the
// chain head epoch, 0 when unknown. Chain reads that fail leave their part of
// the answer out.
func (a *WebRPC) deletionProgress(ctx context.Context, id, head int64) (*PDPDataSetDeletion, error) {
	var rows []deletionRow
	err := a.Deps.DB.Select(ctx, &rows, DELETION_ROW_SELECT_SQL+`
		WHERE dd.id = $1 AND `+DELETION_IN_PROGRESS_SQL, id)
	if err != nil {
		return nil, xerrors.Errorf("load deletion of dataset %d: %w", id, err)
	}
	if len(rows) == 0 {
		return &PDPDataSetDeletion{State: DELETION_STATE_NONE}, nil
	}
	row := rows[0]
	step := deletionStep(row, head)

	out := &PDPDataSetDeletion{
		State:       DELETION_STATE_IN_PROGRESS,
		RequestedBy: deletionRequestedBy(row),
		Step:        step,
	}
	if row.RequestedAt.Valid {
		requestedAt := row.RequestedAt.Time
		out.RequestedAt = &requestedAt
	}

	var terminateTx *PDPDataSetDeletionTx
	if hash := deletionTxHash(row.TerminateTxHash); hash != "" {
		terminateTx, err = a.loadDeletionTx(ctx, hash)
		if err != nil {
			return nil, err
		}
		out.EndService = &PDPDataSetDeletionEndService{Tx: terminateTx}
	} else if step != DELETION_STEP_END_SERVICE {
		out.EndService = &PDPDataSetDeletionEndService{AlreadyEnded: true}
	}

	// Without a Curio transaction the recorded epoch is only known to be the
	// service end while the row still waits for it.
	if row.ServiceTerminationEpoch.Valid && step != DELETION_STEP_END_SERVICE &&
		(terminateTx != nil || step == DELETION_STEP_SERVICE_PERIOD) {
		period := &PDPDataSetDeletionServicePeriod{EndEpoch: row.ServiceTerminationEpoch.Int64}
		if terminateTx != nil {
			period.StartAt = terminateTx.SentAt
		}
		if head > 0 {
			blockDelay := time.Duration(build.BlockDelaySecs) * time.Second
			period.EndAt = epochToCalendarTime(a.chainHeadTime(ctx), head, period.EndEpoch, blockDelay)
		}
		out.ServicePeriod = period
	}

	switch step {
	case DELETION_STEP_LAST_PAYMENT:
		out.LastPayment = a.loadDeletionLastPayment(ctx, id, head)
	case DELETION_STEP_DELETE_ON_CHAIN:
		if hash := deletionTxHash(row.DeleteTxHash); hash != "" {
			tx, err := a.loadDeletionTx(ctx, hash)
			if err != nil {
				return nil, err
			}
			out.DeleteOnChain = &PDPDataSetDeletionDeleteOnChain{Tx: tx}
		}
	case DELETION_STEP_CLEANUP_ON_CHAIN:
		cleanup := &PDPDataSetDeletionCleanup{SlotsLeft: a.loadCleanupSlotsLeft(ctx, id)}
		if hash := deletionTxHash(row.CleanupTxHash); hash != "" {
			cleanup.Tx, err = a.loadDeletionTx(ctx, hash)
			if err != nil {
				return nil, err
			}
		}
		if cleanup.SlotsLeft != nil || cleanup.Tx != nil {
			out.Cleanup = cleanup
		}
	}
	if tx := deletionStepTx(out); tx != nil {
		out.Stalled = tx.Status == DELETION_TX_REORGED
	}

	if row.LastTaskID.Valid && deletionStepTask(step) != "" {
		attempts, err := a.loadDeletionAttempts(ctx, []int64{row.LastTaskID.Int64})
		if err != nil {
			return nil, err
		}
		out.Failure = deletionFailure(step, attempts[row.LastTaskID.Int64], deletionStepTxHash(row, step) != "")
	}
	return out, nil
}

// loadDeletionTx reads the send and wait records of a pipeline transaction.
// hash is a non-empty result of deletionTxHash.
func (a *WebRPC) loadDeletionTx(ctx context.Context, hash string) (*PDPDataSetDeletionTx, error) {
	var rows []struct {
		SentAt        sql.NullTime   `db:"send_time"`
		Status        sql.NullString `db:"tx_status"`
		Success       sql.NullBool   `db:"tx_success"`
		ConfirmedHash sql.NullString `db:"confirmed_tx_hash"`
	}
	err := a.Deps.DB.Select(ctx, &rows, `
		SELECT mse.send_time, mwe.tx_status, mwe.tx_success, mwe.confirmed_tx_hash
		FROM (SELECT $1::text AS hash) h
		LEFT JOIN message_sends_eth mse
		  ON mse.send_success = TRUE
		 AND mse.signed_hash IS NOT NULL
		 AND LOWER(TRIM(BOTH FROM mse.signed_hash)) = h.hash
		LEFT JOIN message_waits_eth mwe
		  ON mwe.signed_tx_hash = h.hash
		LIMIT 1`, hash)
	if err != nil {
		return nil, xerrors.Errorf("load deletion transaction %s: %w", hash, err)
	}

	tx := &PDPDataSetDeletionTx{Hash: hash}
	if len(rows) == 0 {
		return tx, nil
	}
	rec := rows[0]
	if landed := deletionTxHash(rec.ConfirmedHash); landed != "" {
		tx.Hash = landed
	}
	if rec.SentAt.Valid {
		sentAt := rec.SentAt.Time
		tx.SentAt = &sentAt
	}
	tx.Status = deletionTxStatus(rec.Status, rec.Success)
	return tx, nil
}

// loadDeletionAttempts returns the newest history row of each task, keyed by
// task id. Tasks that have not finished an attempt are absent.
func (a *WebRPC) loadDeletionAttempts(ctx context.Context, taskIDs []int64) (map[int64]*deletionAttempt, error) {
	out := make(map[int64]*deletionAttempt, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	var rows []deletionAttempt
	err := a.Deps.DB.Select(ctx, &rows, `
		SELECT DISTINCT ON (task_id) task_id, name, result, COALESCE(err, '') AS err, work_end
		FROM harmony_task_history
		WHERE task_id = ANY($1)
		ORDER BY task_id, work_end DESC, id DESC`, taskIDs)
	if err != nil {
		return nil, xerrors.Errorf("load deletion task attempts: %w", err)
	}
	for i := range rows {
		out[rows[i].TaskID] = &rows[i]
	}
	return out, nil
}

// loadDeletionLastPayment resolves the payment snapshot of a dataset waiting
// for its last settlement. nil when the chain cannot be read.
func (a *WebRPC) loadDeletionLastPayment(ctx context.Context, id, head int64) *PDPDataSetDeletionLastPayment {
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return nil
	}
	chainCtx, cancel := context.WithTimeout(ctx, DELETION_CHAIN_TIMEOUT)
	defer cancel()
	snap, err := paymentstatus.DefaultResolver.Resolve(chainCtx, a.Deps.DB, eclient, id, uint64(head))
	if err != nil {
		log.Warnw("PDPDataSetDeletion: resolve payment status", "id", id, "error", err)
		return nil
	}
	return deletionLastPayment(snap)
}

// loadCleanupSlotsLeft reads how many piece slots PDPVerifier still holds for
// a dataset whose cleanup on chain is under way. nil when the chain cannot be
// read or nothing is left.
func (a *WebRPC) loadCleanupSlotsLeft(ctx context.Context, id int64) *int64 {
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return nil
	}
	verifier, err := contract.NewPDPVerifier(contract.ContractAddresses().PDPVerifier, eclient)
	if err != nil {
		return nil
	}
	chainCtx, cancel := context.WithTimeout(ctx, DELETION_CHAIN_TIMEOUT)
	defer cancel()
	next, err := verifier.GetNextPieceId(contract.EthCallOpts(chainCtx), big.NewInt(id))
	if err != nil {
		log.Warnw("PDPDataSetDeletion: GetNextPieceId", "id", id, "error", err)
		return nil
	}
	if next == nil || next.Sign() <= 0 || !next.IsInt64() {
		return nil
	}
	left := next.Int64()
	return &left
}

// PDPDataSetDeletions lists the datasets whose deletion is in progress. It
// reads no contract.
func (a *WebRPC) PDPDataSetDeletions(ctx context.Context) (PDPDataSetDeletionsResult, error) {
	items, err := a.deletionSummaries(ctx, a.chainHeadEpoch(ctx))
	if err != nil {
		return PDPDataSetDeletionsResult{Items: []PDPDataSetDeletionSummary{}}, err
	}
	return PDPDataSetDeletionsResult{Items: items}, nil
}

// deletionSummaries returns one summary per dataset whose deletion is in
// progress, ordered by id. head is the chain head epoch, 0 when unknown.
func (a *WebRPC) deletionSummaries(ctx context.Context, head int64) ([]PDPDataSetDeletionSummary, error) {
	items := []PDPDataSetDeletionSummary{}

	var rows []deletionRow
	err := a.Deps.DB.Select(ctx, &rows, DELETION_ROW_SELECT_SQL+`
		JOIN pdp_data_sets ds ON ds.id = dd.id
		WHERE `+DELETION_IN_PROGRESS_SQL+`
		ORDER BY dd.id`)
	if err != nil {
		return nil, xerrors.Errorf("list dataset deletions: %w", err)
	}
	if len(rows) == 0 {
		return items, nil
	}

	ids := make([]int64, 0, len(rows))
	steps := make([]string, len(rows))
	txHashes := make([]string, len(rows))
	var taskIDs []int64
	var inFlight []string
	for i, row := range rows {
		ids = append(ids, row.ID)
		steps[i] = deletionStep(row, head)
		if row.LastTaskID.Valid && deletionStepTask(steps[i]) != "" {
			taskIDs = append(taskIDs, row.LastTaskID.Int64)
		}
		txHashes[i] = deletionStepTxHash(row, steps[i])
		if txHashes[i] != "" {
			inFlight = append(inFlight, txHashes[i])
		}
	}

	stats, err := a.loadDataSetStatsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	statsByID := make(map[int64]pdpDataSetStatsRow, len(stats))
	for _, s := range stats {
		statsByID[s.ID] = s
	}
	attempts, err := a.loadDeletionAttempts(ctx, taskIDs)
	if err != nil {
		return nil, err
	}
	reorged, err := a.loadReorgedTxs(ctx, inFlight)
	if err != nil {
		return nil, err
	}

	headTime := a.chainHeadTime(ctx)
	blockDelay := time.Duration(build.BlockDelaySecs) * time.Second
	for i, row := range rows {
		step := steps[i]
		item := PDPDataSetDeletionSummary{
			ID:          row.ID,
			RequestedBy: deletionRequestedBy(row),
			Step:        step,
			Stalled:     reorged[txHashes[i]],
			ObjectCount: statsByID[row.ID].ObjectCount,
			SizeBytes:   statsByID[row.ID].SizeBytes,
		}
		if row.RequestedAt.Valid {
			requestedAt := row.RequestedAt.Time
			item.RequestedAt = &requestedAt
		}
		if row.LastTaskID.Valid {
			item.Failing = deletionFailure(step, attempts[row.LastTaskID.Int64], txHashes[i] != "") != nil
		}
		if step == DELETION_STEP_SERVICE_PERIOD && head > 0 {
			item.ServicePeriodEndsAt = epochToCalendarTime(headTime, head, row.ServiceTerminationEpoch.Int64, blockDelay)
		}
		items = append(items, item)
	}
	return items, nil
}

// loadReorgedTxs returns which of the transactions have a wait record marked
// as removed by a chain reorg. hashes are results of deletionTxHash.
func (a *WebRPC) loadReorgedTxs(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := make(map[string]bool, len(hashes))
	if len(hashes) == 0 {
		return out, nil
	}
	var reorged []string
	err := a.Deps.DB.Select(ctx, &reorged, `
		SELECT signed_tx_hash
		FROM message_waits_eth
		WHERE signed_tx_hash = ANY($1) AND tx_status = 'reorged'`, hashes)
	if err != nil {
		return nil, xerrors.Errorf("load reorged deletion transactions: %w", err)
	}
	for _, hash := range reorged {
		out[hash] = true
	}
	return out, nil
}

// markDeleting flags the summaries whose deletion is in progress.
func (a *WebRPC) markDeleting(ctx context.Context, items []PDPDataSetSummary) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]int64, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	var deleting []int64
	err := a.Deps.DB.Select(ctx, &deleting, `
		SELECT dd.id
		FROM pdp_delete_data_set dd
		WHERE dd.id = ANY($1) AND `+DELETION_IN_PROGRESS_SQL, ids)
	if err != nil {
		return xerrors.Errorf("mark datasets being deleted: %w", err)
	}
	inProgress := make(map[int64]bool, len(deleting))
	for _, id := range deleting {
		inProgress[id] = true
	}
	for i := range items {
		items[i].Deleting = inProgress[items[i].ID]
	}
	return nil
}
