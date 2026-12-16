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
	"github.com/filecoin-project/curio/lib/ipniplan"
	"github.com/filecoin-project/curio/market/indexstore"
)

func TestIntegration_SkipNotIndexableAdvertisesPieceCID(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	hs, err := hashfolder.NewCluster(ctx, db, []hashfolder.LocalDrive{{StorageID: "test-disk", Root: t.TempDir()}}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hs.Close() })

	const rawSize, paddedSize = 127, 128
	v1, err := commcid.DataCommitmentV1ToCID(bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)
	pieceCID := v1.String()
	v2, err := commcid.PieceCidV2FromV1(v1, rawSize)
	require.NoError(t, err)
	digest, err := hashfolder.CIDHash(v2)
	require.NoError(t, err)
	target, err := hs.Public.Target(ctx, digest)
	require.NoError(t, err)
	_, err = hs.Public.WriteLocal(target, v2, bytes.NewReader(make([]byte, rawSize)))
	require.NoError(t, err)

	var parkedID, refID, id int64
	require.NoError(t, db.QueryRow(ctx, `INSERT INTO parked_pieces
		(piece_cid, piece_padded_size, piece_raw_size, complete, long_term)
		VALUES ($1, $2, $3, TRUE, TRUE) RETURNING id`, pieceCID, paddedSize, rawSize).Scan(&parkedID))
	require.NoError(t, db.QueryRow(ctx, `INSERT INTO parked_piece_refs (piece_id, long_term)
		VALUES ($1, TRUE) RETURNING ref_id`, parkedID).Scan(&refID))
	require.NoError(t, db.QueryRow(ctx, `INSERT INTO pdp_piecerefs
		(service, piece_cid, piece_ref, needs_indexing, indexing_task_id)
		VALUES ('public', $1, $2, TRUE, 77) RETURNING id`, pieceCID, refID).Scan(&id))

	task := &PDPIndexingV0Task{db: db, hs: hs}
	done, err := task.skipNotIndexable(ctx, harmonytask.TaskID(77), id, pieceCID, rawSize, paddedSize, ErrPieceNotIndexable)
	require.NoError(t, err)
	require.True(t, done)

	var epoch int64
	var needsIndexing, needsIPNI bool
	var claim *int64
	require.NoError(t, db.QueryRow(ctx, `SELECT ipni_plan_epoch, needs_indexing, needs_ipni, indexing_task_id
		FROM pdp_piecerefs WHERE id = $1`, id).Scan(&epoch, &needsIndexing, &needsIPNI, &claim))
	require.NotZero(t, epoch)
	require.False(t, needsIndexing)
	require.True(t, needsIPNI, "the piece-CID ad is still published")
	require.Nil(t, claim)

	ads, err := ipniplan.LoadAds(ctx, db, pieceCID, paddedSize)
	require.NoError(t, err)
	require.Len(t, ads, 1)
	require.Equal(t, ipniplan.SLOT_PUBLIC_PIECE, ads[0].Slot)
	require.Equal(t, ipniplan.ENTRIES_EXPLICIT, ads[0].EntriesKind)

	// Without the claim the row is not updated.
	_, err = task.skipNotIndexable(ctx, harmonytask.TaskID(78), id, pieceCID, rawSize, paddedSize, ErrPieceNotIndexable)
	require.Error(t, err)
}

func TestIndexPDPv0ErrPieceNotIndexable(t *testing.T) {
	run := func(t *testing.T, piece testPiece) error {
		t.Helper()
		recs := make(chan indexstore.Record, 128)
		aggRecs := make(chan indexstore.Record, 128)
		_, _, err := IndexPDPv0(piece.pieceCIDV2, bytes.NewReader(piece.raw), piece.pieceSize, recs, aggRecs, make(chan struct{}))
		close(recs)
		close(aggRecs)
		return err
	}

	t.Run("plain CAR indexes", func(t *testing.T) {
		require.NoError(t, run(t, makeCARPiece(t, 512)))
	})

	t.Run("plain non-CAR piece", func(t *testing.T) {
		err := run(t, makePiece(t, bytes.Repeat([]byte("this whole piece is not a CAR"), 6)))
		require.ErrorIs(t, err, ErrPieceNotIndexable)
	})

	t.Run("aggregate segment that is not a CAR", func(t *testing.T) {
		noCAR := makePiece(t, bytes.Repeat([]byte("this segment is not a CAR"), 6))
		err := run(t, makeAggregatePiece(t, noCAR, makeCARPiece(t, 384)))
		require.ErrorIs(t, err, ErrPieceNotIndexable)
	})
}

func TestIndexCARTruncatedSectionIsNotIndexable(t *testing.T) {
	piece := makeCARPiece(t, 512)
	truncated := piece.raw[:len(piece.raw)-5]

	recs := make(chan indexstore.Record, 128)
	_, _, _, err := IndexCAR(bytes.NewReader(truncated), 4<<20, recs, make(chan struct{}))
	close(recs)

	require.ErrorIs(t, err, ErrPieceNotIndexable)
}
