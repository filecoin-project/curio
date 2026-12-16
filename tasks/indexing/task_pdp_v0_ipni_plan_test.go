package indexing

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/lib/hashfolder"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

func TestIntegration_IPNIPlanTaskDisablesItselfWhenDone(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	hs, err := hashfolder.NewCluster(ctx, db, []hashfolder.LocalDrive{{StorageID: "test-disk", Root: t.TempDir()}}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hs.Close() })

	_, err = db.Exec(ctx, `INSERT INTO pdp_data_sets
		(id, create_message_hash, service, proving_period, challenge_window, init_ready, ipfs_indexing, acl)
		VALUES (1, 'create-1', 'public', 100, 10, FALSE, FALSE, 0)`)
	require.NoError(t, err)

	addPiece := func(pieceCID string) int64 {
		var parkedID, refID, id int64
		require.NoError(t, db.QueryRow(ctx, `INSERT INTO parked_pieces
			(piece_cid, piece_padded_size, piece_raw_size, complete, long_term)
			VALUES ($1, 128, 127, TRUE, TRUE) RETURNING id`, pieceCID).Scan(&parkedID))
		require.NoError(t, db.QueryRow(ctx, `INSERT INTO parked_piece_refs (piece_id, long_term)
			VALUES ($1, TRUE) RETURNING ref_id`, parkedID).Scan(&refID))
		require.NoError(t, db.QueryRow(ctx, `INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref, indexed_at)
			VALUES ('public', $1, $2, NOW()) RETURNING id`, pieceCID, refID).Scan(&id))
		_, err := db.Exec(ctx, `INSERT INTO pdp_data_set_pieces
			(data_set, piece, add_message_hash, add_message_index, piece_id, sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref)
			VALUES (1, $1, 'add', 0, $2, $1, 0, 128, $3)`, pieceCID, id, id)
		require.NoError(t, err)
		return id
	}
	disabled := func() bool {
		var n int
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM harmony_task_singleton_disabled WHERE task_name = $1`,
			tasknames.PDPv0_IPNIPlan).Scan(&n))
		return n > 0
	}

	v1, err := commcid.DataCommitmentV1ToCID(bytes.Repeat([]byte{3}, 32))
	require.NoError(t, err)
	addPiece(v1.String())
	badRef := addPiece("not-a-piece-cid")

	task := NewPDPV0IPNIPlanTask(db, hs)
	run := func() {
		done, err := task.Do(ctx, harmonytask.TaskID(1), func() bool { return true })
		require.NoError(t, err)
		require.True(t, done, "a run ends either way; the adder schedules the next")
	}

	run()
	require.False(t, disabled(), "a piece still owes a plan")

	// Once the failing piece is gone there is nothing left, so the task retires.
	_, err = db.Exec(ctx, `DELETE FROM pdp_data_set_pieces WHERE pdp_pieceref = $1`, badRef)
	require.NoError(t, err)
	run()
	require.True(t, disabled())
}
