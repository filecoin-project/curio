package webrpc

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/build"
	"github.com/filecoin-project/curio/deps"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/lib/lazy"
	"github.com/filecoin-project/curio/pdp/paymentstatus"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

func TestDeletionStep(t *testing.T) {
	epoch := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	hash := sql.NullString{String: "0xabc", Valid: true}

	const head = int64(1000)
	tests := []struct {
		name string
		row  deletionRow
		head int64
		want string
	}{
		{"requested, nothing sent", deletionRow{}, head, DELETION_STEP_END_SERVICE},
		{"terminate tx in flight", deletionRow{AfterTerminateService: true, TerminateTxHash: hash}, head, DELETION_STEP_END_SERVICE},
		{"service ends later", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head + 1)}, head, DELETION_STEP_SERVICE_PERIOD},
		{"service ended, payment not settled", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head)}, head, DELETION_STEP_LAST_PAYMENT},
		{"deletion allowed", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head), DeletionAllowed: true}, head, DELETION_STEP_DELETE_ON_CHAIN},
		{"delete tx in flight", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head), DeletionAllowed: true, AfterDeleteDataSet: true, DeleteTxHash: hash}, head, DELETION_STEP_DELETE_ON_CHAIN},
		{"deleted on chain, cleanup left", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head), DeletionAllowed: true, AfterDeleteDataSet: true}, head, DELETION_STEP_CLEANUP_ON_CHAIN},

		{"head unknown, nothing sent", deletionRow{}, 0, DELETION_STEP_END_SERVICE},
		{"head unknown, service period not comparable", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head)}, 0, DELETION_STEP_SERVICE_PERIOD},
		{"head unknown, deletion allowed", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head), DeletionAllowed: true}, 0, DELETION_STEP_DELETE_ON_CHAIN},
		{"head unknown, delete tx in flight", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head), AfterDeleteDataSet: true, DeleteTxHash: hash}, 0, DELETION_STEP_DELETE_ON_CHAIN},
		{"head unknown, cleanup", deletionRow{AfterTerminateService: true, ServiceTerminationEpoch: epoch(head), AfterDeleteDataSet: true}, 0, DELETION_STEP_CLEANUP_ON_CHAIN},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, deletionStep(tc.row, tc.head))
		})
	}
}

func TestDeletionTxStatus(t *testing.T) {
	status := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	success := func(ok bool) sql.NullBool { return sql.NullBool{Bool: ok, Valid: true} }

	tests := []struct {
		name    string
		status  sql.NullString
		success sql.NullBool
		want    string
	}{
		{"no wait record", sql.NullString{}, sql.NullBool{}, ""},
		{"pending", status("pending"), sql.NullBool{}, DELETION_TX_PENDING},
		{"confirmed", status("confirmed"), success(true), DELETION_TX_CONFIRMED},
		{"confirmed, executed without success", status("confirmed"), success(false), DELETION_TX_FAILED},
		{"marked failed", status("failed"), sql.NullBool{}, DELETION_TX_FAILED},
		{"removed by a reorg", status("reorged"), sql.NullBool{}, DELETION_TX_REORGED},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, deletionTxStatus(tc.status, tc.success))
		})
	}
}

func TestDeletionFailure(t *testing.T) {
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	attempt := func(name string, result bool, errText string) *deletionAttempt {
		return &deletionAttempt{TaskID: 7, Name: name, Result: result, Err: errText, WorkEnd: at}
	}
	failed := &PDPDataSetDeletionFailure{At: at, Error: "out of gas", TaskID: 7}

	tests := []struct {
		name       string
		step       string
		attempt    *deletionAttempt
		txInFlight bool
		want       *PDPDataSetDeletionFailure
	}{
		{"latest attempt failed", DELETION_STEP_DELETE_ON_CHAIN, attempt(tasknames.PDPv0_DelDataSet, false, "error: out of gas"), false, failed},
		{"latest attempt succeeded", DELETION_STEP_DELETE_ON_CHAIN, attempt(tasknames.PDPv0_DelDataSet, true, ""), false, nil},
		{"failure left by an earlier step", DELETION_STEP_DELETE_ON_CHAIN, attempt(tasknames.PDPv0_TermFWSS, false, "error: out of gas"), false, nil},
		{"a transaction was sent since", DELETION_STEP_DELETE_ON_CHAIN, attempt(tasknames.PDPv0_DelDataSet, false, "error: out of gas"), true, nil},
		{"attempt preempted", DELETION_STEP_CLEANUP_ON_CHAIN, attempt(tasknames.PDPv0_Cleanup, false, DELETION_ATTEMPT_PREEMPTED), false, nil},
		{"no attempt recorded", DELETION_STEP_END_SERVICE, nil, false, nil},
		{"step without a task", DELETION_STEP_SERVICE_PERIOD, attempt(tasknames.PDPv0_TermFWSS, false, "error: out of gas"), false, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, deletionFailure(tc.step, tc.attempt, tc.txInFlight))
		})
	}
}

func TestDeletionLastPayment(t *testing.T) {
	epoch := func(v int64) *int64 { return &v }
	unsettled := 10 * int64(build.BlockDelaySecs)

	tests := []struct {
		name string
		snap paymentstatus.Snapshot
		want *PDPDataSetDeletionLastPayment
	}{
		{"part of the service is unsettled", paymentstatus.Snapshot{SettledUpTo: epoch(90), RailEndEpoch: epoch(100)}, &PDPDataSetDeletionLastPayment{UnsettledSeconds: &unsettled}},
		{"settled up to the rail end", paymentstatus.Snapshot{SettledUpTo: epoch(100), RailEndEpoch: epoch(100)}, &PDPDataSetDeletionLastPayment{Settled: true}},
		{"rail zeroed after its final settlement", paymentstatus.Snapshot{RailFinalized: true}, &PDPDataSetDeletionLastPayment{Settled: true}},
		{"no settle position", paymentstatus.Snapshot{RailEndEpoch: epoch(100)}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, deletionLastPayment(tc.snap))
		})
	}
}

const (
	delFailingDataSet        = int64(930_000_000_001) // operator, end service, task failing
	delPendingTxDataSet      = int64(930_000_000_002) // client, end service, terminate tx pending
	delServicePeriodDataSet  = int64(930_000_000_003) // operator, service period, terminate tx replaced and confirmed
	delUnrequestedDataSet    = int64(930_000_000_004) // nobody asked, delete tx failed on chain
	delLastPaymentDataSet    = int64(930_000_000_005) // operator, last payment, terminate tx reorged
	delCleanupDataSet        = int64(930_000_000_006) // operator, cleanup, batch confirmed
	delIdleRowDataSet        = int64(930_000_000_007) // pipeline row nobody asked for, outside the delete stage
	delNoRowDataSet          = int64(930_000_000_008) // no pipeline row
	delEndedElsewhereDataSet = int64(930_000_000_009) // operator, service period, service ended on chain without a Curio tx
	delStalledDataSet        = int64(930_000_000_010) // operator, end service, terminate tx reorged before the row advanced
	delPrunedWaitDataSet     = int64(930_000_000_011) // operator, last payment, wait record of the terminate tx pruned

	delHead = int64(1000)

	delFailingTask = int64(7001)
	delPendingTask = int64(7002)

	delPendingTerminateHash = "0x02aa"
	delReplacedHash         = "0x03aa"
	delLandedHash           = "0x03bb"
	delFailedDeleteHash     = "0x04aa"
	delReorgedHash          = "0x05aa"
	delCleanupHash          = "0x06aa"
	delStalledHash          = "0x10aa"
	delPrunedWaitHash       = "0x11aa"
)

var (
	delRequestedAt = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	delSentAt      = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	delFailedAt    = time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC)
)

func newDeletionTestRPC(db *harmonydb.DB) *WebRPC {
	return &WebRPC{Deps: &deps.Deps{
		DB: db,
		EthClient: lazy.MakeLazy(func() (ethchain.EthClient, error) {
			return nil, errors.New("eth client unavailable")
		}),
	}}
}

func insertDeletionFixtures(t *testing.T, ctx context.Context, db *harmonydb.DB) {
	t.Helper()
	for _, id := range []int64{
		delFailingDataSet, delPendingTxDataSet, delServicePeriodDataSet, delUnrequestedDataSet,
		delLastPaymentDataSet, delCleanupDataSet, delIdleRowDataSet, delNoRowDataSet,
		delEndedElsewhereDataSet, delStalledDataSet, delPrunedWaitDataSet,
	} {
		insertRequestDeletionDataSet(t, ctx, db, id)
	}

	_, err := db.Exec(ctx, `
		INSERT INTO pdp_delete_data_set (
			id, client_requested_termination, termination_extra_data, operator_requested_deletion,
			termination_requested_at, after_terminate_service, terminate_tx_hash, service_termination_epoch,
			deletion_allowed, after_delete_data_set, delete_tx_hash, cleanup_pieces_tx_hash, last_task_id
		)
		VALUES
			($1, FALSE, NULL,   TRUE,  $8,   FALSE, NULL, NULL, FALSE, FALSE, NULL, NULL, $9),
			($2, TRUE,  '\x01', FALSE, $8,   TRUE,  $11,  NULL, FALSE, FALSE, NULL, NULL, $10),
			($3, FALSE, NULL,   TRUE,  $8,   TRUE,  $12,  2000, FALSE, FALSE, NULL, NULL, NULL),
			($4, FALSE, NULL,   FALSE, NULL, TRUE,  NULL, 500,  TRUE,  TRUE,  $13,  NULL, NULL),
			($5, FALSE, NULL,   TRUE,  NULL, TRUE,  $14,  500,  FALSE, FALSE, NULL, NULL, NULL),
			($6, FALSE, NULL,   TRUE,  $8,   TRUE,  NULL, 500,  TRUE,  TRUE,  NULL, $15,  NULL),
			($7, FALSE, NULL,   FALSE, NULL, FALSE, NULL, NULL, FALSE, FALSE, NULL, NULL, NULL),
			($16, FALSE, NULL,  TRUE,  $8,   TRUE,  NULL, 2000, FALSE, FALSE, NULL, NULL, NULL),
			($17, FALSE, NULL,  TRUE,  $8,   TRUE,  $18,  NULL, FALSE, FALSE, NULL, NULL, NULL),
			($19, FALSE, NULL,  TRUE,  $8,   TRUE,  $20,  500,  FALSE, FALSE, NULL, NULL, NULL)
	`, delFailingDataSet, delPendingTxDataSet, delServicePeriodDataSet, delUnrequestedDataSet,
		delLastPaymentDataSet, delCleanupDataSet, delIdleRowDataSet,
		delRequestedAt, delFailingTask, delPendingTask,
		delPendingTerminateHash, delReplacedHash, delFailedDeleteHash, delReorgedHash, delCleanupHash,
		delEndedElsewhereDataSet, delStalledDataSet, delStalledHash,
		delPrunedWaitDataSet, delPrunedWaitHash)
	require.NoError(t, err)

	for nonce, hash := range []string{delPendingTerminateHash, delReplacedHash, delFailedDeleteHash, delReorgedHash, delCleanupHash, delStalledHash, delPrunedWaitHash} {
		_, err = db.Exec(ctx, `
			INSERT INTO message_sends_eth (
				from_address, to_address, send_reason, unsigned_tx, unsigned_hash,
				nonce, signed_tx, signed_hash, send_time, send_success
			)
			VALUES ('0xsender', '0xcontract', 'test', '\x00', $1, $2, '\x00', $1, $3, TRUE)
		`, hash, nonce, delSentAt)
		require.NoError(t, err)
	}

	_, err = db.Exec(ctx, `
		INSERT INTO message_waits_eth (signed_tx_hash, tx_status, tx_success, confirmed_tx_hash)
		VALUES
			($1, 'pending',   NULL,  NULL),
			($2, 'confirmed', TRUE,  $6),
			($3, 'confirmed', FALSE, $3),
			($4, 'reorged',   NULL,  NULL),
			($5, 'confirmed', TRUE,  $5),
			($7, 'reorged',   NULL,  NULL)
	`, delPendingTerminateHash, delReplacedHash, delFailedDeleteHash, delReorgedHash, delCleanupHash, delLandedHash, delStalledHash)
	require.NoError(t, err)

	_, err = db.Exec(ctx, `
		INSERT INTO harmony_task_history (
			task_id, name, posted, work_start, work_end, result, completed_by_host_and_port, err
		)
		VALUES
			($1, $3, $4, $4, $4, FALSE, 'test:1', 'error: first try'),
			($1, $3, $5, $5, $5, FALSE, 'test:1', 'error: FWSS view unavailable'),
			($2, $3, $5, $5, $5, FALSE, 'test:1', 'error: before the transaction went out')
	`, delFailingTask, delPendingTask, tasknames.PDPv0_TermFWSS, delSentAt, delFailedAt)
	require.NoError(t, err)
}

func TestIntegration_DeletionProgress(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	rpc := newDeletionTestRPC(db)
	insertDeletionFixtures(t, ctx, db)

	progress := func(t *testing.T, id, head int64) *PDPDataSetDeletion {
		t.Helper()
		got, err := rpc.deletionProgress(ctx, id, head)
		require.NoError(t, err)
		return got
	}

	t.Run("operator request with a failing task", func(t *testing.T) {
		got := progress(t, delFailingDataSet, delHead)
		require.Equal(t, DELETION_STATE_IN_PROGRESS, got.State)
		require.Equal(t, DELETION_REQUESTED_BY_OPERATOR, got.RequestedBy)
		require.True(t, delRequestedAt.Equal(*got.RequestedAt))
		require.Equal(t, DELETION_STEP_END_SERVICE, got.Step)
		require.Nil(t, got.EndService, "nothing was sent yet")
		require.NotNil(t, got.Failure)
		require.Equal(t, delFailingTask, got.Failure.TaskID)
		require.Equal(t, "FWSS view unavailable", got.Failure.Error, "the newest attempt is the one shown")
		require.True(t, delFailedAt.Equal(got.Failure.At))
	})

	t.Run("client request with a pending transaction", func(t *testing.T) {
		got := progress(t, delPendingTxDataSet, delHead)
		require.Equal(t, DELETION_REQUESTED_BY_CLIENT, got.RequestedBy)
		require.Equal(t, DELETION_STEP_END_SERVICE, got.Step)
		require.False(t, got.EndService.AlreadyEnded)
		require.Equal(t, delPendingTerminateHash, got.EndService.Tx.Hash)
		require.Equal(t, DELETION_TX_PENDING, got.EndService.Tx.Status)
		require.True(t, delSentAt.Equal(*got.EndService.Tx.SentAt))
		require.Nil(t, got.ServicePeriod)
		require.Nil(t, got.Failure, "a failure before the transaction went out is over")
	})

	t.Run("service period after a replaced transaction", func(t *testing.T) {
		got := progress(t, delServicePeriodDataSet, delHead)
		require.Equal(t, DELETION_STEP_SERVICE_PERIOD, got.Step)
		require.Equal(t, delLandedHash, got.EndService.Tx.Hash, "the hash that landed, not the first one sent")
		require.Equal(t, DELETION_TX_CONFIRMED, got.EndService.Tx.Status)
		require.Equal(t, int64(2000), got.ServicePeriod.EndEpoch)
		require.True(t, delSentAt.Equal(*got.ServicePeriod.StartAt))
		require.True(t, got.ServicePeriod.EndAt.After(time.Now()))

		got = progress(t, delServicePeriodDataSet, 0)
		require.Equal(t, DELETION_STEP_SERVICE_PERIOD, got.Step)
		require.Nil(t, got.ServicePeriod.EndAt, "no date without the chain head")
		require.NotNil(t, got.ServicePeriod.StartAt)
	})

	t.Run("row nobody asked for, delete transaction failed on chain", func(t *testing.T) {
		got := progress(t, delUnrequestedDataSet, delHead)
		require.Empty(t, got.RequestedBy)
		require.Nil(t, got.RequestedAt)
		require.Equal(t, DELETION_STEP_DELETE_ON_CHAIN, got.Step)
		require.Equal(t, &PDPDataSetDeletionEndService{AlreadyEnded: true}, got.EndService)
		require.Nil(t, got.ServicePeriod, "without a Curio transaction the recorded epoch is not shown as the service end")
		require.Equal(t, delFailedDeleteHash, got.DeleteOnChain.Tx.Hash)
		require.Equal(t, DELETION_TX_FAILED, got.DeleteOnChain.Tx.Status)
	})

	t.Run("last payment after the terminate transaction was reorged", func(t *testing.T) {
		got := progress(t, delLastPaymentDataSet, delHead)
		require.Equal(t, DELETION_STEP_LAST_PAYMENT, got.Step)
		require.Nil(t, got.RequestedAt, "this request has no recorded time")
		require.Equal(t, DELETION_TX_REORGED, got.EndService.Tx.Status)
		require.False(t, got.Stalled, "the reorged transaction belongs to a finished step")
		require.True(t, got.ServicePeriod.EndAt.Before(time.Now()))
		require.Nil(t, got.LastPayment, "the rail cannot be read without the chain")
	})

	t.Run("last payment after the wait record was pruned", func(t *testing.T) {
		got := progress(t, delPrunedWaitDataSet, delHead)
		require.Equal(t, DELETION_STEP_LAST_PAYMENT, got.Step)
		require.Equal(t, delPrunedWaitHash, got.EndService.Tx.Hash)
		require.Empty(t, got.EndService.Tx.Status, "wait records are pruned 30 days after confirmation")
		require.True(t, delSentAt.Equal(*got.EndService.Tx.SentAt))
		require.True(t, delSentAt.Equal(*got.ServicePeriod.StartAt))
	})

	t.Run("cleanup on chain", func(t *testing.T) {
		got := progress(t, delCleanupDataSet, delHead)
		require.Equal(t, DELETION_STEP_CLEANUP_ON_CHAIN, got.Step)
		require.Nil(t, got.Cleanup.SlotsLeft, "the count cannot be read without the chain")
		require.Equal(t, delCleanupHash, got.Cleanup.Tx.Hash)
		require.Equal(t, DELETION_TX_CONFIRMED, got.Cleanup.Tx.Status)
		require.Nil(t, got.DeleteOnChain)
	})

	t.Run("service ended on chain without a Curio transaction", func(t *testing.T) {
		got := progress(t, delEndedElsewhereDataSet, delHead)
		require.Equal(t, DELETION_STEP_SERVICE_PERIOD, got.Step)
		require.Equal(t, &PDPDataSetDeletionEndService{AlreadyEnded: true}, got.EndService)
		require.Equal(t, int64(2000), got.ServicePeriod.EndEpoch)
		require.True(t, got.ServicePeriod.EndAt.After(time.Now()), "the recorded epoch is the service end while the row waits for it")
		require.Nil(t, got.ServicePeriod.StartAt, "the start is unknown without a Curio transaction")
	})

	t.Run("terminate transaction reorged before the row advanced", func(t *testing.T) {
		got := progress(t, delStalledDataSet, delHead)
		require.Equal(t, DELETION_STEP_END_SERVICE, got.Step)
		require.Equal(t, DELETION_TX_REORGED, got.EndService.Tx.Status)
		require.True(t, got.Stalled)
		require.Nil(t, got.Failure)
	})

	t.Run("no deletion in progress", func(t *testing.T) {
		for _, id := range []int64{delIdleRowDataSet, delNoRowDataSet} {
			require.Equal(t, &PDPDataSetDeletion{State: DELETION_STATE_NONE}, progress(t, id, delHead))
		}
	})
}

func TestIntegration_DeletionSummaries(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	rpc := newDeletionTestRPC(db)
	insertDeletionFixtures(t, ctx, db)

	type row struct {
		step    string
		by      string
		failing bool
		stalled bool
		hasEnd  bool
	}
	summarize := func(head int64) map[int64]row {
		items, err := rpc.deletionSummaries(ctx, head)
		require.NoError(t, err)
		out := make(map[int64]row, len(items))
		lastID := int64(0)
		for _, item := range items {
			require.Greater(t, item.ID, lastID, "ordered by id")
			lastID = item.ID
			require.Zero(t, item.SizeBytes, "data sets below the at-risk scan size are listed too")
			out[item.ID] = row{step: item.Step, by: item.RequestedBy, failing: item.Failing, stalled: item.Stalled, hasEnd: item.ServicePeriodEndsAt != nil}
		}
		return out
	}

	require.Equal(t, map[int64]row{
		delFailingDataSet:        {step: DELETION_STEP_END_SERVICE, by: DELETION_REQUESTED_BY_OPERATOR, failing: true},
		delPendingTxDataSet:      {step: DELETION_STEP_END_SERVICE, by: DELETION_REQUESTED_BY_CLIENT},
		delServicePeriodDataSet:  {step: DELETION_STEP_SERVICE_PERIOD, by: DELETION_REQUESTED_BY_OPERATOR, hasEnd: true},
		delUnrequestedDataSet:    {step: DELETION_STEP_DELETE_ON_CHAIN},
		delLastPaymentDataSet:    {step: DELETION_STEP_LAST_PAYMENT, by: DELETION_REQUESTED_BY_OPERATOR},
		delCleanupDataSet:        {step: DELETION_STEP_CLEANUP_ON_CHAIN, by: DELETION_REQUESTED_BY_OPERATOR},
		delEndedElsewhereDataSet: {step: DELETION_STEP_SERVICE_PERIOD, by: DELETION_REQUESTED_BY_OPERATOR, hasEnd: true},
		delStalledDataSet:        {step: DELETION_STEP_END_SERVICE, by: DELETION_REQUESTED_BY_OPERATOR, stalled: true},
		delPrunedWaitDataSet:     {step: DELETION_STEP_LAST_PAYMENT, by: DELETION_REQUESTED_BY_OPERATOR},
	}, summarize(delHead), "rows nobody asked for outside the delete stage are left out")

	withoutHead := summarize(0)
	require.Equal(t, row{step: DELETION_STEP_SERVICE_PERIOD, by: DELETION_REQUESTED_BY_OPERATOR}, withoutHead[delServicePeriodDataSet], "no end date without the chain head")
	require.Equal(t, DELETION_STEP_SERVICE_PERIOD, withoutHead[delLastPaymentDataSet].step, "the service period cannot be compared with an unknown head")
}

func TestIntegration_MarkDeleting(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	rpc := newDeletionTestRPC(db)
	insertDeletionFixtures(t, ctx, db)

	items := []PDPDataSetSummary{{ID: delFailingDataSet}, {ID: delUnrequestedDataSet}, {ID: delIdleRowDataSet}, {ID: delNoRowDataSet}}
	require.NoError(t, rpc.markDeleting(ctx, items))

	deleting := make(map[int64]bool, len(items))
	for _, item := range items {
		deleting[item.ID] = item.Deleting
	}
	require.Equal(t, map[int64]bool{
		delFailingDataSet:     true,
		delUnrequestedDataSet: true,
		delIdleRowDataSet:     false,
		delNoRowDataSet:       false,
	}, deleting)
}
