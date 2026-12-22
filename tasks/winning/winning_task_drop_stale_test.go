package winning

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/go-state-types/abi"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

func TestDropStaleWinPost(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	const (
		spID         = uint64(8240)
		otherSpID    = uint64(8241)
		nextEpoch    = abi.ChainEpoch(100)
		staleEpoch   = abi.ChainEpoch(90)
		currentEpoch = nextEpoch // same as about-to-add; must stay
	)

	var machineID int
	require.NoError(t, db.QueryRow(ctx, `
		INSERT INTO harmony_machines (host_and_port, cpu, ram, gpu)
		VALUES ('drop-stale-test:1', 1, 1, 0)
		RETURNING id
	`).Scan(&machineID))

	insert := func(taskID int64, sp uint64, epoch abi.ChainEpoch, owner *int) {
		t.Helper()
		_, err := db.Exec(ctx, `
			INSERT INTO harmony_task (id, posted_time, added_by, name, owner_id)
			VALUES ($1, CURRENT_TIMESTAMP, 0, $2, $3)
		`, taskID, tasknames.WinPost, owner)
		require.NoError(t, err)

		_, err = db.Exec(ctx, `
			INSERT INTO mining_tasks (task_id, sp_id, epoch, base_compute_time)
			VALUES ($1, $2, $3, $4)
		`, taskID, sp, epoch, time.Now().UTC())
		require.NoError(t, err)

		_, err = db.Exec(ctx, `
			INSERT INTO mining_base_block (task_id, sp_id, block_cid)
			VALUES ($1, $2, $3)
		`, taskID, sp, fmt.Sprintf("bafy2bzacedropstale%d", taskID))
		require.NoError(t, err)
	}

	const (
		staleUnownedID = int64(101)
		staleOwnedID   = int64(102)
		currentID      = int64(103)
		otherMinerID   = int64(104)
	)

	insert(staleUnownedID, spID, staleEpoch, nil)
	insert(staleOwnedID, spID, staleEpoch-1, &machineID)
	insert(currentID, spID, currentEpoch, nil)
	insert(otherMinerID, otherSpID, staleEpoch, nil)

	n, err := dropStaleWinPost(ctx, db, spID, nextEpoch)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	harmonyExists := func(id int64) bool {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM harmony_task WHERE id = $1`, id).Scan(&count))
		return count == 1
	}
	miningExists := func(id int64) bool {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM mining_tasks WHERE task_id = $1`, id).Scan(&count))
		return count == 1
	}

	require.False(t, harmonyExists(staleUnownedID), "older unowned WinPost for this miner must be deleted")
	require.True(t, miningExists(staleUnownedID), "mining_tasks history must remain")

	require.True(t, harmonyExists(staleOwnedID), "owned WinPost must stay")
	require.True(t, miningExists(staleOwnedID))

	require.True(t, harmonyExists(currentID), "epoch being added must stay")
	require.True(t, miningExists(currentID))

	require.True(t, harmonyExists(otherMinerID), "other miner WinPost must stay")
	require.True(t, miningExists(otherMinerID))
}
