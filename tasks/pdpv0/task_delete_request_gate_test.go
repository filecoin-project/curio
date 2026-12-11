package pdpv0

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/lib/ethchain"
)

const (
	gateClientDataSet      = int64(910_000_000_001)
	gateOperatorDataSet    = int64(910_000_000_002)
	gateUnrequestedDataSet = int64(910_000_000_003)
)

type gateBlockNumberClient struct {
	ethchain.EthClient
	block uint64
}

func (c gateBlockNumberClient) BlockNumber(context.Context) (uint64, error) {
	return c.block, nil
}

func gateAddTaskFunc(t *testing.T, ctx context.Context, db *harmonydb.DB) harmonytask.AddTaskFunc {
	t.Helper()
	return func(extraInfo func(harmonytask.TaskID, *harmonydb.Tx) (bool, error)) {
		_, err := db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
			var taskID int64
			err := tx.QueryRow(`
				INSERT INTO harmony_task (posted_time, added_by, name)
				VALUES (NOW(), 1, 'test')
				RETURNING id
			`).Scan(&taskID)
			if err != nil {
				return false, err
			}
			return extraInfo(harmonytask.TaskID(taskID), tx)
		})
		require.NoError(t, err)
	}
}

func insertGateRows(t *testing.T, ctx context.Context, db *harmonydb.DB, readyForDelete bool) {
	t.Helper()
	var epoch sql.NullInt64
	if readyForDelete {
		epoch = sql.NullInt64{Int64: 100, Valid: true}
	}
	_, err := db.Exec(ctx, `
		INSERT INTO pdp_delete_data_set (
			id, client_requested_termination, termination_extra_data, operator_requested_deletion,
			after_terminate_service, service_termination_epoch, deletion_allowed
		)
		VALUES
			($1, TRUE, '\x01', FALSE, $4, $5, $4),
			($2, FALSE, NULL, TRUE, $4, $5, $4),
			($3, FALSE, NULL, FALSE, $4, $5, $4)
	`, gateClientDataSet, gateOperatorDataSet, gateUnrequestedDataSet, readyForDelete, epoch)
	require.NoError(t, err)
}

type gateSchedule struct {
	terminate map[int64]bool
	delete    map[int64]bool
}

func loadGateSchedule(t *testing.T, ctx context.Context, db *harmonydb.DB) gateSchedule {
	t.Helper()
	var rows []struct {
		ID        int64 `db:"id"`
		Terminate bool  `db:"terminate_scheduled"`
		Delete    bool  `db:"delete_scheduled"`
	}
	require.NoError(t, db.Select(ctx, &rows, `
		SELECT id,
		       terminate_service_task_id IS NOT NULL AS terminate_scheduled,
		       delete_data_set_task_id IS NOT NULL AS delete_scheduled
		FROM pdp_delete_data_set
	`))
	out := gateSchedule{terminate: map[int64]bool{}, delete: map[int64]bool{}}
	for _, row := range rows {
		out.terminate[row.ID] = row.Terminate
		out.delete[row.ID] = row.Delete
	}
	return out
}

func TestIntegration_TerminateFWSSSchedule_OnlyRequestedDeletions(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	insertGateRows(t, ctx, db, false)

	task := &TerminateFWSSTask{db: db}
	require.NoError(t, task.schedule(ctx, gateAddTaskFunc(t, ctx, db)))

	require.Equal(t, map[int64]bool{
		gateClientDataSet:      true,
		gateOperatorDataSet:    true,
		gateUnrequestedDataSet: false,
	}, loadGateSchedule(t, ctx, db).terminate)
}

func TestIntegration_DeleteDataSetSchedule_OnlyRequestedDeletions(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	insertGateRows(t, ctx, db, true)

	task := &DeleteDataSetTask{db: db, ethClient: gateBlockNumberClient{block: 200}}
	require.NoError(t, task.schedule(ctx, gateAddTaskFunc(t, ctx, db)))

	require.Equal(t, map[int64]bool{
		gateClientDataSet:      true,
		gateOperatorDataSet:    true,
		gateUnrequestedDataSet: false,
	}, loadGateSchedule(t, ctx, db).delete)
}

func TestIntegration_DeletionSchedules_RecordLastTask(t *testing.T) {
	type taskIDs struct {
		Last      sql.NullInt64 `db:"last_task_id"`
		Terminate sql.NullInt64 `db:"terminate_service_task_id"`
		Delete    sql.NullInt64 `db:"delete_data_set_task_id"`
		Cleanup   sql.NullInt64 `db:"cleanup_pieces_task_id"`
	}

	tests := []struct {
		name          string
		insert        func(t *testing.T, ctx context.Context, db *harmonydb.DB)
		schedule      func(ctx context.Context, db *harmonydb.DB, addTask harmonytask.AddTaskFunc) error
		stageTask     func(taskIDs) sql.NullInt64
		wantScheduled int
	}{
		{
			name: "terminate service",
			insert: func(t *testing.T, ctx context.Context, db *harmonydb.DB) {
				insertGateRows(t, ctx, db, false)
			},
			schedule: func(ctx context.Context, db *harmonydb.DB, addTask harmonytask.AddTaskFunc) error {
				return (&TerminateFWSSTask{db: db}).schedule(ctx, addTask)
			},
			stageTask:     func(ids taskIDs) sql.NullInt64 { return ids.Terminate },
			wantScheduled: 2,
		},
		{
			name: "delete data set",
			insert: func(t *testing.T, ctx context.Context, db *harmonydb.DB) {
				insertGateRows(t, ctx, db, true)
			},
			schedule: func(ctx context.Context, db *harmonydb.DB, addTask harmonytask.AddTaskFunc) error {
				return (&DeleteDataSetTask{db: db, ethClient: gateBlockNumberClient{block: 200}}).schedule(ctx, addTask)
			},
			stageTask:     func(ids taskIDs) sql.NullInt64 { return ids.Delete },
			wantScheduled: 2,
		},
		{
			name: "cleanup pieces",
			insert: func(t *testing.T, ctx context.Context, db *harmonydb.DB) {
				_, err := db.Exec(ctx, `
					INSERT INTO pdp_delete_data_set (
						id, after_terminate_service, service_termination_epoch, deletion_allowed, after_delete_data_set
					)
					VALUES ($1, TRUE, 100, TRUE, TRUE)
				`, gateUnrequestedDataSet)
				require.NoError(t, err)
			},
			schedule: func(ctx context.Context, db *harmonydb.DB, addTask harmonytask.AddTaskFunc) error {
				return (&CleanupPiecesTask{db: db}).schedule(ctx, addTask)
			},
			stageTask:     func(ids taskIDs) sql.NullInt64 { return ids.Cleanup },
			wantScheduled: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := harmonydb.NewFromConfigWithITestID(t)
			require.NoError(t, err)
			tc.insert(t, ctx, db)
			require.NoError(t, tc.schedule(ctx, db, gateAddTaskFunc(t, ctx, db)))

			var rows []taskIDs
			require.NoError(t, db.Select(ctx, &rows, `
				SELECT last_task_id, terminate_service_task_id, delete_data_set_task_id, cleanup_pieces_task_id
				FROM pdp_delete_data_set
			`))
			scheduled := 0
			for _, row := range rows {
				stageTask := tc.stageTask(row)
				require.Equal(t, stageTask, row.Last, "last_task_id follows the task scheduled for the row")
				if stageTask.Valid {
					scheduled++
				}
			}
			require.Equal(t, tc.wantScheduled, scheduled)
		})
	}
}
