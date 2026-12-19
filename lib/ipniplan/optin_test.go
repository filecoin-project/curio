package ipniplan

import (
	"bytes"
	"context"
	"database/sql"
	"testing"

	"github.com/ipfs/go-cid"
	car "github.com/ipld/go-car"
	"github.com/stretchr/testify/require"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/hashfolder"
)

const (
	testRawSize    = 127
	testPaddedSize = 128
)

type optInFixture struct {
	t        *testing.T
	ctx      context.Context
	db       *harmonydb.DB
	hs       *hashfolder.Cluster
	nextLink int64
}

func newOptInFixture(t *testing.T) *optInFixture {
	t.Helper()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	hs, err := hashfolder.NewCluster(context.Background(), db, []hashfolder.LocalDrive{{StorageID: "test-disk", Root: t.TempDir()}}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hs.Close() })
	return &optInFixture{t: t, ctx: context.Background(), db: db, hs: hs}
}

// pieceCID returns a distinct v1 piece CID string for n.
func pieceCID(t *testing.T, n byte) string {
	t.Helper()
	c, err := commcid.DataCommitmentV1ToCID(bytes.Repeat([]byte{n}, 32))
	require.NoError(t, err)
	return c.String()
}

// placeOpen writes a file for the piece into open-pieces.
func (f *optInFixture) placeOpen(pieceCID string) {
	f.t.Helper()
	v1, err := cid.Parse(pieceCID)
	require.NoError(f.t, err)
	pc, err := commcid.PieceCidV2FromV1(v1, testRawSize)
	require.NoError(f.t, err)
	digest, err := hashfolder.CIDHash(pc)
	require.NoError(f.t, err)
	target, err := f.hs.Public.Target(f.ctx, digest)
	require.NoError(f.t, err)
	_, err = f.hs.Public.WriteLocal(target, pc, bytes.NewReader(make([]byte, testRawSize)))
	require.NoError(f.t, err)
}

// dataSet inserts a data set. ipfsIndexing nil leaves the flag unresolved.
func (f *optInFixture) dataSet(id int64, ipfsIndexing *bool) {
	f.t.Helper()
	_, err := f.db.Exec(f.ctx, `INSERT INTO pdp_data_sets
		(id, create_message_hash, service, proving_period, challenge_window, init_ready, ipfs_indexing, acl)
		VALUES ($1, $2, 'public', 100, 10, FALSE, $3, 0)`, id, "create-"+string(rune('a'+id)), ipfsIndexing)
	require.NoError(f.t, err)
}

// secure marks a data set as read-restricted.
func (f *optInFixture) secure(id int64) {
	f.t.Helper()
	_, err := f.db.Exec(f.ctx, `UPDATE pdp_data_sets SET acl = 1 WHERE id = $1`, id)
	require.NoError(f.t, err)
}

// ref inserts a piece ref. indexed stamps indexed_at. queued sets needs_indexing with no task.
func (f *optInFixture) ref(pieceCID string, indexed, queued bool) int64 {
	f.t.Helper()
	var parkedID, refID, pdpRef int64
	err := f.db.QueryRow(f.ctx, `SELECT id FROM parked_pieces WHERE piece_cid = $1`, pieceCID).Scan(&parkedID)
	if err != nil {
		require.NoError(f.t, f.db.QueryRow(f.ctx, `INSERT INTO parked_pieces
			(piece_cid, piece_padded_size, piece_raw_size, complete, long_term)
			VALUES ($1, $2, $3, TRUE, TRUE) RETURNING id`, pieceCID, testPaddedSize, testRawSize).Scan(&parkedID))
	}
	require.NoError(f.t, f.db.QueryRow(f.ctx, `INSERT INTO parked_piece_refs (piece_id, long_term)
		VALUES ($1, TRUE) RETURNING ref_id`, parkedID).Scan(&refID))
	require.NoError(f.t, f.db.QueryRow(f.ctx, `INSERT INTO pdp_piecerefs
		(service, piece_cid, piece_ref, indexed_at, needs_indexing)
		VALUES ('public', $1, $2, CASE WHEN $3 THEN NOW() END, $4) RETURNING id`, pieceCID, refID, indexed, queued).Scan(&pdpRef))
	return pdpRef
}

func (f *optInFixture) link(dataSetID int64, pieceCID string, pdpRef int64) {
	f.t.Helper()
	f.nextLink++
	_, err := f.db.Exec(f.ctx, `INSERT INTO pdp_data_set_pieces
		(data_set, piece, add_message_hash, add_message_index, piece_id, sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref)
		VALUES ($1, $2, 'add', 0, $3, $2, 0, 128, $4)`, dataSetID, pieceCID, f.nextLink, pdpRef)
	require.NoError(f.t, err)
}

// pieceAdd inserts one add row. dataSet 0 leaves data_set null. A nil messageOK leaves
// add_message_ok unset. piecesAdded false with a nil or true messageOK is still in flight.
func (f *optInFixture) pieceAdd(dataSet int64, pieceCID string, pdpRef int64, hash string, piecesAdded bool, messageOK *bool) {
	f.t.Helper()
	var ds any
	if dataSet != 0 {
		ds = dataSet
	}
	_, err := f.db.Exec(f.ctx, `INSERT INTO pdp_data_set_piece_adds
		(data_set, piece, add_message_hash, add_message_index, sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref, pieces_added, add_message_ok)
		VALUES ($1, $2, $3, 0, $2, 0, 128, $4, $5, $6)`, ds, pieceCID, hash, pdpRef, piecesAdded, messageOK)
	require.NoError(f.t, err)
}

// ads returns the slots and entries kinds of the recorded plan, by slot.
func (f *optInFixture) ads(pieceCID string) map[int]int16 {
	f.t.Helper()
	ads, err := LoadAds(f.ctx, f.db, pieceCID, testPaddedSize)
	require.NoError(f.t, err)
	out := map[int]int16{}
	for _, ad := range ads {
		out[ad.Slot] = ad.EntriesKind
	}
	return out
}

type refState struct {
	PlanEpoch     int64         `db:"ipni_plan_epoch"`
	NeedsIndexing bool          `db:"needs_indexing"`
	NeedsIPNI     bool          `db:"needs_ipni"`
	IndexingTask  sql.NullInt64 `db:"indexing_task_id"`
}

func (f *optInFixture) state(pdpRef int64) refState {
	f.t.Helper()
	var s refState
	require.NoError(f.t, f.db.QueryRow(f.ctx, `SELECT ipni_plan_epoch, needs_indexing, needs_ipni, indexing_task_id
		FROM pdp_piecerefs WHERE id = $1`, pdpRef).Scan(&s.PlanEpoch, &s.NeedsIndexing, &s.NeedsIPNI, &s.IndexingTask))
	return s
}

func (f *optInFixture) sync(pieceCID string) {
	f.t.Helper()
	require.NoError(f.t, SyncFromCluster(f.ctx, f.db, f.hs, pieceCID, testRawSize, testPaddedSize))
}

// backfill runs the backfill and expects it to finish.
func (f *optInFixture) backfill() {
	f.t.Helper()
	complete, err := RecordMissingIPNIPlans(f.ctx, f.db, f.hs)
	require.NoError(f.t, err)
	require.True(f.t, complete)
	// A finished backfill stays finished.
	complete, err = RecordMissingIPNIPlans(f.ctx, f.db, f.hs)
	require.NoError(f.t, err)
	require.True(f.t, complete)
}

func ptr(b bool) *bool { return &b }

var pieceOnlySlots = map[int]int16{SLOT_PUBLIC_PIECE: ENTRIES_EXPLICIT}

func TestIntegration_PieceIndexOptIn(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))
	f.dataSet(2, ptr(true))
	f.dataSet(3, nil)

	cases := []struct {
		piece byte
		sets  []int64
		want  OptIn
	}{
		{1, nil, OPT_IN_UNRESOLVED},
		{2, []int64{1}, OPT_IN_NO},
		{3, []int64{2}, OPT_IN_YES},
		{4, []int64{3}, OPT_IN_UNRESOLVED},
		{5, []int64{1, 3}, OPT_IN_UNRESOLVED},
		{6, []int64{1, 2}, OPT_IN_YES},
	}
	for _, tc := range cases {
		piece := pieceCID(t, tc.piece)
		ref := f.ref(piece, true, true)
		for _, ds := range tc.sets {
			f.link(ds, piece, ref)
		}
		got, err := pieceIndexOptIn(f.ctx, f.db, piece)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "case %d", tc.piece)
	}

	// A pending add whose data set row does not exist yet leaves a false link unresolved.
	pending := pieceCID(t, 7)
	ref := f.ref(pending, true, true)
	f.link(1, pending, ref)
	f.pieceAdd(0, pending, ref, "pending-create", false, nil)
	got, err := pieceIndexOptIn(f.ctx, f.db, pending)
	require.NoError(t, err)
	require.Equal(t, OPT_IN_UNRESOLVED, got)
}

func TestIntegration_FinishedAddsDoNotChangeOptInOrPlacement(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))
	f.dataSet(2, ptr(true))
	f.secure(2)

	// Held only by the public opted-out set. The other rows are a completed add
	// and a failed add into the secured opted-in set, plus a failed create-and-add.
	piece := pieceCID(t, 1)
	ref := f.ref(piece, false, false)
	f.link(1, piece, ref)
	f.pieceAdd(2, piece, ref, "done-add", true, ptr(true))
	f.pieceAdd(2, piece, ref, "failed-add", false, ptr(false))
	f.pieceAdd(0, piece, ref, "failed-create", false, ptr(false))

	got, err := pieceIndexOptIn(f.ctx, f.db, piece)
	require.NoError(t, err)
	require.Equal(t, OPT_IN_NO, got)

	sets, err := pieceDataSets(f.ctx, f.db, piece)
	require.NoError(t, err)
	require.Equal(t, int64(1), sets.Links)
	require.Equal(t, int64(0), sets.Secured)
	inOpen, inACL := sets.placement()
	require.True(t, inOpen)
	require.False(t, inACL)

	f.backfill()
	require.Equal(t, pieceOnlySlots, f.ads(piece))
	require.False(t, f.state(ref).NeedsIndexing)
}

func TestIntegration_SyncOptedOutAdvertisesPieceCIDOnly(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))

	// A piece that is never indexed still gets its piece-CID ad.
	piece := pieceCID(t, 1)
	f.placeOpen(piece)
	ref := f.ref(piece, false, false)
	f.link(1, piece, ref)

	f.sync(piece)
	got := f.state(ref)
	require.NotZero(t, got.PlanEpoch)
	require.True(t, got.NeedsIPNI)
	require.False(t, got.NeedsIndexing, "no payload ad, so nothing to index")
	require.Equal(t, pieceOnlySlots, f.ads(piece))

	// A second sync changes nothing.
	f.sync(piece)
	require.Equal(t, got, f.state(ref))
}

func TestIntegration_GuardedPieceOnlyLeavesOptedInQueue(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(true))

	// The outer check can have seen an opt-out. By the write, AddPieces has opted in
	// and queued indexing. The guarded write must leave both the plan and the queue.
	piece := pieceCID(t, 1)
	ref := f.ref(piece, false, true)
	f.link(1, piece, ref)

	wrote, err := writePieceOnly(f.ctx, f.db, piece, f.v2(piece), testPaddedSize, true, false, true, false, indexClaim{})
	require.NoError(t, err)
	require.False(t, wrote)

	got := f.state(ref)
	require.Zero(t, got.PlanEpoch)
	require.True(t, got.NeedsIndexing)
	require.Empty(t, f.ads(piece))
}

func TestIntegration_SyncOptedInWaitsForIndex(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(true))

	waiting := pieceCID(t, 1)
	f.placeOpen(waiting)
	waitingRef := f.ref(waiting, false, true)
	f.link(1, waiting, waitingRef)
	f.sync(waiting)
	require.Zero(t, f.state(waitingRef).PlanEpoch, "an opted-in piece waits for its index")
	require.Empty(t, f.ads(waiting))

	done := pieceCID(t, 2)
	f.placeOpen(done)
	doneRef := f.ref(done, true, false)
	f.link(1, done, doneRef)
	f.sync(done)
	got := f.state(doneRef)
	require.NotZero(t, got.PlanEpoch)
	require.Equal(t, map[int]int16{0: ENTRIES_PAYLOAD, SLOT_PUBLIC_PIECE: ENTRIES_EXPLICIT}, f.ads(done))
}

func TestIntegration_SyncPieceOnlyDropsQueuedIndexing(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(true))

	piece := pieceCID(t, 1)
	f.placeOpen(piece)
	ref := f.ref(piece, false, true)
	f.link(1, piece, ref)

	require.NoError(t, SyncPieceOnly(f.ctx, f.db, f.hs, piece, testRawSize, testPaddedSize))
	got := f.state(ref)
	require.NotZero(t, got.PlanEpoch)
	require.True(t, got.NeedsIPNI)
	require.False(t, got.NeedsIndexing)
	require.Equal(t, pieceOnlySlots, f.ads(piece))
}

func TestIntegration_SyncPieceOnlyClaimedLeavesPlanWhenClaimIsGone(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(true))

	piece := pieceCID(t, 1)
	f.placeOpen(piece)
	ref := f.ref(piece, false, true)
	f.link(1, piece, ref)
	_, err := f.db.Exec(f.ctx, `UPDATE pdp_piecerefs SET indexing_task_id = 77 WHERE id = $1`, ref)
	require.NoError(t, err)

	// A full plan is already stored. The indexing task 77 still owns the ref.
	full, err := Plan(f.v2(piece), true, false, cid.Undef)
	require.NoError(t, err)
	_, err = ReplaceAds(f.ctx, f.db, piece, testPaddedSize, full, false, true)
	require.NoError(t, err)
	before := f.state(ref)
	require.NotZero(t, before.PlanEpoch)
	require.True(t, before.IndexingTask.Valid)
	payload := map[int]int16{0: ENTRIES_PAYLOAD, SLOT_PUBLIC_PIECE: ENTRIES_EXPLICIT}
	require.Equal(t, payload, f.ads(piece))

	err = SyncPieceOnlyClaimed(f.ctx, f.db, f.hs, piece, testRawSize, testPaddedSize, ref, 78)
	require.Error(t, err)
	require.Equal(t, before, f.state(ref), "a stale claim does not replace the plan or release the owner")
	require.Equal(t, payload, f.ads(piece))

	require.NoError(t, SyncPieceOnlyClaimed(f.ctx, f.db, f.hs, piece, testRawSize, testPaddedSize, ref, 77))
	got := f.state(ref)
	require.False(t, got.NeedsIndexing)
	require.False(t, got.IndexingTask.Valid)
	require.True(t, got.NeedsIPNI)
	require.Equal(t, pieceOnlySlots, f.ads(piece))
}

func TestIntegration_BackfillPlansOptedOutPieces(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))
	f.dataSet(2, ptr(true))

	// Opted out and never indexed: planned with its piece-CID ad.
	out := pieceCID(t, 1)
	f.placeOpen(out)
	outRef := f.ref(out, false, false)
	f.link(1, out, outRef)

	// Opted in and not indexed yet: left for the indexing task.
	in := pieceCID(t, 2)
	f.placeOpen(in)
	inRef := f.ref(in, false, true)
	f.link(2, in, inRef)

	// Held by an opted-in data set too: left for the indexing task.
	mixed := pieceCID(t, 3)
	f.placeOpen(mixed)
	mixedRef := f.ref(mixed, false, true)
	f.link(1, mixed, mixedRef)
	f.link(2, mixed, mixedRef)

	// Opted out, but a leftover plan from the old backfill queued its indexing.
	stale := pieceCID(t, 4)
	f.placeOpen(stale)
	staleRef := f.ref(stale, true, false)
	f.link(1, stale, staleRef)
	staleV1, err := cid.Parse(stale)
	require.NoError(t, err)
	stalePC, err := commcid.PieceCidV2FromV1(staleV1, testRawSize)
	require.NoError(t, err)
	staleFull, err := Plan(stalePC, true, false, cid.Undef)
	require.NoError(t, err)
	_, err = ReplaceAds(f.ctx, f.db, stale, testPaddedSize, staleFull, true, false) // the v1.29.5 backfill
	require.NoError(t, err)
	require.True(t, f.state(staleRef).NeedsIndexing)
	require.Equal(t, map[int]int16{0: ENTRIES_PAYLOAD, SLOT_PUBLIC_PIECE: ENTRIES_EXPLICIT}, f.ads(stale))

	// Same, but a task has claimed the ref and keeps running.
	claimed := pieceCID(t, 5)
	f.placeOpen(claimed)
	claimedRef := f.ref(claimed, true, true)
	f.link(1, claimed, claimedRef)
	var liveTask int64
	require.NoError(t, f.db.QueryRow(f.ctx, `INSERT INTO harmony_task (posted_time, added_by, name)
		VALUES (NOW(), 1, 'index') RETURNING id`).Scan(&liveTask))
	_, err = f.db.Exec(f.ctx, `UPDATE pdp_piecerefs SET indexing_task_id = $2 WHERE id = $1`, claimedRef, liveTask)
	require.NoError(t, err)

	// The indexing task used its retries. Harmony deleted the task and left the id.
	exhausted := pieceCID(t, 6)
	f.placeOpen(exhausted)
	exhaustedRef := f.ref(exhausted, true, true)
	f.link(1, exhausted, exhaustedRef)
	_, err = f.db.Exec(f.ctx, `UPDATE pdp_piecerefs
		SET indexing_task_id = 999999, ipni_plan_epoch = 1
		WHERE id = $1`, exhaustedRef)
	require.NoError(t, err)

	f.backfill()

	got := f.state(outRef)
	require.NotZero(t, got.PlanEpoch)
	require.True(t, got.NeedsIPNI)
	require.False(t, got.NeedsIndexing)
	require.Equal(t, pieceOnlySlots, f.ads(out))

	for name, ref := range map[string]int64{"opted in": inRef, "mixed": mixedRef} {
		s := f.state(ref)
		require.Zero(t, s.PlanEpoch, name)
		require.True(t, s.NeedsIndexing, name)
	}

	require.False(t, f.state(staleRef).NeedsIndexing, "queued indexing of an opted-out piece is dropped")
	require.Equal(t, pieceOnlySlots, f.ads(stale))

	s := f.state(claimedRef)
	require.True(t, s.NeedsIndexing, "a claimed ref keeps running")
	require.True(t, s.IndexingTask.Valid)
	require.Equal(t, liveTask, s.IndexingTask.Int64)

	s = f.state(exhaustedRef)
	require.False(t, s.NeedsIndexing, "a task Harmony already deleted does not keep the piece queued")
	require.False(t, s.IndexingTask.Valid)
	require.Equal(t, pieceOnlySlots, f.ads(exhausted))
}

func TestPlanPieceOnlyMatchesPlan(t *testing.T) {
	piece, err := commcid.DataCommitmentToPieceCidv2(bytes.Repeat([]byte{9}, 32), testRawSize)
	require.NoError(t, err)

	// The same piece and private ads as the full plan, without payload or root ads.
	root, err := cid.Decode("bafkreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy")
	require.NoError(t, err)
	full, err := Plan(piece, true, true, root)
	require.NoError(t, err)
	var want []Ad
	for _, ad := range full {
		if ad.EntriesKind == ENTRIES_PAYLOAD || ad.Slot == SLOT_PRIVATE_ROOT {
			continue
		}
		want = append(want, ad)
	}
	got, err := PlanPieceOnly(piece, true, true)
	require.NoError(t, err)
	require.True(t, adsEqual(want, got))

	none, err := PlanPieceOnly(piece, false, false)
	require.NoError(t, err)
	require.Empty(t, none)
}

func TestIntegration_ReleaseIndexedClaimKeepsPrivateIndexRequest(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(true))

	root, err := cid.Decode("bafkreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy")
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, car.WriteHeader(&car.CarHeader{Roots: []cid.Cid{root}, Version: 1}, &buf))
	raw := buf.Bytes()
	rawSize := int64(len(raw))
	paddedSize := rawSize

	piece := pieceCID(t, 1)
	v1, err := cid.Parse(piece)
	require.NoError(t, err)
	pc, err := commcid.PieceCidV2FromV1(v1, uint64(rawSize))
	require.NoError(t, err)
	digest, err := hashfolder.CIDHash(pc)
	require.NoError(t, err)
	openTarget, err := f.hs.Public.Target(f.ctx, digest)
	require.NoError(t, err)
	_, err = f.hs.Public.WriteLocal(openTarget, pc, bytes.NewReader(raw))
	require.NoError(t, err)
	aclTarget, err := f.hs.ACL.Target(f.ctx, digest)
	require.NoError(t, err)
	_, err = f.hs.ACL.WriteLocal(aclTarget, pc, bytes.NewReader(raw))
	require.NoError(t, err)

	var parkedID, pieceRef, ref int64
	require.NoError(t, f.db.QueryRow(f.ctx, `INSERT INTO parked_pieces
		(piece_cid, piece_padded_size, piece_raw_size, complete, long_term)
		VALUES ($1, $2, $3, TRUE, TRUE) RETURNING id`, piece, paddedSize, rawSize).Scan(&parkedID))
	require.NoError(t, f.db.QueryRow(f.ctx, `INSERT INTO parked_piece_refs (piece_id, long_term)
		VALUES ($1, TRUE) RETURNING ref_id`, parkedID).Scan(&pieceRef))
	require.NoError(t, f.db.QueryRow(f.ctx, `INSERT INTO pdp_piecerefs
		(service, piece_cid, piece_ref, indexed_at, needs_indexing, indexing_task_id)
		VALUES ('public', $1, $2, NOW(), TRUE, 77) RETURNING id`, piece, pieceRef).Scan(&ref))
	f.link(1, piece, ref)
	f.secure(1)

	require.NoError(t, SyncFromCluster(f.ctx, f.db, f.hs, piece, rawSize, paddedSize))
	require.NoError(t, ReleaseIndexedClaim(f.ctx, f.db, piece, ref, 77, false))

	got := f.state(ref)
	require.True(t, got.NeedsIndexing, "an ACL copy placed during the public index still needs the private index")
	require.False(t, got.IndexingTask.Valid)
	ads, err := LoadAds(f.ctx, f.db, piece, paddedSize)
	require.NoError(t, err)
	var sawRoot bool
	for _, ad := range ads {
		if ad.Slot == SLOT_PRIVATE_ROOT {
			sawRoot = true
		}
	}
	require.True(t, sawRoot)

	_, err = f.db.Exec(f.ctx, `UPDATE pdp_piecerefs SET indexing_task_id = 78 WHERE id = $1`, ref)
	require.NoError(t, err)
	require.NoError(t, ReleaseIndexedClaim(f.ctx, f.db, piece, ref, 78, true))
	got = f.state(ref)
	require.False(t, got.NeedsIndexing)
	require.False(t, got.IndexingTask.Valid)
}
