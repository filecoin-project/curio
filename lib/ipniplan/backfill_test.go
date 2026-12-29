package ipniplan

import (
	"fmt"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/ipni/go-libipni/metadata"
	"github.com/stretchr/testify/require"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/market/ipni/types"
)

const testProvider = "test-provider"

// provider registers the PDP IPNI provider the live ads belong to.
func (f *optInFixture) provider() {
	f.t.Helper()
	_, err := f.db.Exec(f.ctx, `INSERT INTO ipni_peerid (priv_key, peer_id, sp_id) VALUES ('\x01', $1, $2)`, testProvider, PDP_IPNI_SP_ID)
	require.NoError(f.t, err)
}

// publish inserts one published ad for the piece context and returns its CID string.
func (f *optInFixture) publish(pieceCID string, ctxID, md []byte, isRm bool) {
	f.t.Helper()
	f.nextLink++
	_, err := f.db.Exec(f.ctx, `INSERT INTO ipni
		(ad_cid, context_id, metadata, is_rm, provider, addresses, signature, entries, piece_cid, piece_size)
		VALUES ($1, $2, $3, $4, $5, 'addr', '\x01', 'entries', $6, $7)`,
		"ad-"+string(rune('a'+f.nextLink)), ctxID, md, isRm, testProvider, pieceCID, testPaddedSize)
	require.NoError(f.t, err)
}

func (f *optInFixture) v2(pieceCID string) cid.Cid {
	f.t.Helper()
	v1, err := cid.Parse(pieceCID)
	require.NoError(f.t, err)
	pc, err := commcid.PieceCidV2FromV1(v1, testRawSize)
	require.NoError(f.t, err)
	return pc
}

func TestIntegration_BackfillRecordsLiveAdsWithoutHashSpace(t *testing.T) {
	f := newOptInFixture(t)
	f.provider()
	f.dataSet(1, ptr(true))

	// Indexed, opted in, and already advertised. The file is not placed, so a plan
	// that came from the hash space would be empty.
	piece := pieceCID(t, 1)
	ref := f.ref(piece, true, false)
	f.link(1, piece, ref)
	pc := f.v2(piece)

	payloadCtx, err := types.PayloadContextID(pc)
	require.NoError(t, err)
	pubPieceCtx, err := PublicPieceContextID(pc)
	require.NoError(t, err)
	removedCtx, err := PieceContextID(pc)
	require.NoError(t, err)
	pubMD, err := types.BuildPieceMetadata(false)
	require.NoError(t, err)
	pieceMD, err := metadata.FilecoinPieceHttp{}.MarshalBinary()
	require.NoError(t, err)
	f.publish(piece, payloadCtx, pubMD, false)
	f.publish(piece, pubPieceCtx, pieceMD, false)
	f.publish(piece, removedCtx, []byte("old-md"), false)
	f.publish(piece, removedCtx, []byte("old-md"), true) // a later removal

	f.backfill()

	got := f.state(ref)
	require.NotZero(t, got.PlanEpoch)
	require.False(t, got.NeedsIPNI, "everything recorded is already published")
	require.False(t, got.NeedsIndexing)

	ads, err := LoadAds(f.ctx, f.db, piece, testPaddedSize)
	require.NoError(t, err)
	byCtx := map[string]Ad{}
	for _, ad := range ads {
		byCtx[string(ad.ContextID)] = ad
	}
	require.Len(t, byCtx, 2, "the removed context is not planned")
	require.Equal(t, Ad{ContextID: payloadCtx, Metadata: pubMD, Slot: 0, EntriesKind: ENTRIES_PAYLOAD, Entries: []byte{}}, byCtx[string(payloadCtx)])
	pub := byCtx[string(pubPieceCtx)]
	require.Equal(t, SLOT_PUBLIC_PIECE, pub.Slot)
	require.Equal(t, ENTRIES_EXPLICIT, pub.EntriesKind)
	require.Equal(t, pieceMD, pub.Metadata)
	require.Equal(t, []byte(pc.Hash()), pub.Entries)
}

func TestIntegration_BackfillSkipsLiveAdsWhilePublishPending(t *testing.T) {
	f := newOptInFixture(t)
	f.provider()
	f.dataSet(1, ptr(true))

	// The private ad is already live. needs_ipni is still set because the public
	// payload ad has not been published. The file is in open-pieces.
	piece := pieceCID(t, 1)
	f.placeOpen(piece)
	ref := f.ref(piece, true, false)
	f.link(1, piece, ref)
	pc := f.v2(piece)
	privMD, err := types.BuildPieceMetadata(true)
	require.NoError(t, err)
	privCtx, err := PieceContextID(pc)
	require.NoError(t, err)
	f.publish(piece, privCtx, privMD, false)
	_, err = f.db.Exec(f.ctx, `UPDATE pdp_piecerefs SET needs_ipni = TRUE WHERE id = $1`, ref)
	require.NoError(t, err)

	f.backfill()

	got := f.state(ref)
	require.NotZero(t, got.PlanEpoch)
	require.True(t, got.NeedsIPNI)
	require.Equal(t, map[int]int16{0: ENTRIES_PAYLOAD, SLOT_PUBLIC_PIECE: ENTRIES_EXPLICIT}, f.ads(piece))
}

func TestIntegration_BackfillSkipsPayloadFlagWithPrivateMetadata(t *testing.T) {
	f := newOptInFixture(t)
	f.provider()
	f.dataSet(1, ptr(true))

	// v1.29.4 published private ads with the payload flag 0x01.
	piece := pieceCID(t, 1)
	f.placeOpen(piece)
	ref := f.ref(piece, true, false)
	f.link(1, piece, ref)
	pc := f.v2(piece)
	secure, err := types.BuildPieceMetadata(true)
	require.NoError(t, err)
	payloadCtx, err := types.PayloadContextID(pc)
	require.NoError(t, err)
	f.publish(piece, payloadCtx, secure, false)

	f.backfill()

	got := f.state(ref)
	require.NotZero(t, got.PlanEpoch)
	require.True(t, got.NeedsIPNI, "the live ad is not reused, so the hash-space plan is published")
	require.Equal(t, map[int]int16{0: ENTRIES_PAYLOAD, SLOT_PUBLIC_PIECE: ENTRIES_EXPLICIT}, f.ads(piece))
	ads, err := LoadAds(f.ctx, f.db, piece, testPaddedSize)
	require.NoError(t, err)
	for _, ad := range ads {
		require.False(t, types.MetadataIsSecure(ad.Metadata))
	}
}

func TestIntegration_BackfillLeavesANewerPlanIntact(t *testing.T) {
	f := newOptInFixture(t)
	f.provider()
	f.dataSet(1, ptr(true))

	// Live ads still name the public piece context. A placement plan written
	// since then kept only the payload and removed that context.
	piece := pieceCID(t, 1)
	ref := f.ref(piece, true, false)
	f.link(1, piece, ref)
	pc := f.v2(piece)
	payloadCtx, err := types.PayloadContextID(pc)
	require.NoError(t, err)
	pubPieceCtx, err := PublicPieceContextID(pc)
	require.NoError(t, err)
	pubMD, err := types.BuildPieceMetadata(false)
	require.NoError(t, err)
	pieceMD, err := metadata.FilecoinPieceHttp{}.MarshalBinary()
	require.NoError(t, err)
	f.publish(piece, payloadCtx, pubMD, false)
	f.publish(piece, pubPieceCtx, pieceMD, false)
	_, err = f.db.Exec(f.ctx, `INSERT INTO pdp_ipni_ad
		(piece_cid, piece_size, context_id, metadata, slot, entries_kind, entries)
		VALUES ($1, $2, $3, $4, 0, $5, '')`, piece, testPaddedSize, payloadCtx, pubMD, ENTRIES_PAYLOAD)
	require.NoError(t, err)
	_, err = f.db.Exec(f.ctx, `UPDATE pdp_piecerefs SET ipni_plan_epoch = 2 WHERE id = $1`, ref)
	require.NoError(t, err)

	recorded, err := recordLiveAds(f.ctx, f.db, piece, pc, testPaddedSize)
	require.NoError(t, err)
	require.True(t, recorded)

	got := f.state(ref)
	require.Equal(t, int64(2), got.PlanEpoch)
	require.False(t, got.NeedsIPNI)
	ads, err := LoadAds(f.ctx, f.db, piece, testPaddedSize)
	require.NoError(t, err)
	require.Len(t, ads, 1)
	require.Equal(t, payloadCtx, ads[0].ContextID)
}

func TestIntegration_BackfillFallsBackWhenLiveAdHasNoPlanForm(t *testing.T) {
	f := newOptInFixture(t)
	f.provider()
	f.dataSet(1, ptr(true))

	piece := pieceCID(t, 1)
	f.placeOpen(piece)
	ref := f.ref(piece, true, false)
	f.link(1, piece, ref)
	pc := f.v2(piece)

	// A legacy encrypted payload ad: the plan table has no row for it.
	legacy, err := (&types.PdpIpniContext{PieceCID: pc, Flags: types.PDP_IPNI_FLAG_PAYLOAD | types.PDP_IPNI_FLAG_ENCRYPTED}).Marshal()
	require.NoError(t, err)
	f.publish(piece, legacy, []byte("legacy-md"), false)

	f.backfill()

	got := f.state(ref)
	require.NotZero(t, got.PlanEpoch)
	require.True(t, got.NeedsIPNI, "the full sync queues the publisher")
	require.Equal(t, map[int]int16{0: ENTRIES_PAYLOAD, SLOT_PUBLIC_PIECE: ENTRIES_EXPLICIT}, f.ads(piece))
}

func TestIntegration_BackfillPlacesOptedOutPiecesFromDataSets(t *testing.T) {
	f := newOptInFixture(t)
	f.provider()
	f.dataSet(1, ptr(false))
	f.dataSet(2, ptr(false))
	f.secure(2)

	// Nothing is placed in the hash space: the data sets say where the pieces go.
	open := pieceCID(t, 1)
	openRef := f.ref(open, true, false)
	f.link(1, open, openRef)

	secured := pieceCID(t, 2)
	securedRef := f.ref(secured, true, false)
	f.link(2, secured, securedRef)

	both := pieceCID(t, 3)
	bothRef := f.ref(both, true, false)
	f.link(1, both, bothRef)
	f.link(2, both, bothRef)

	f.backfill()

	for _, ref := range []int64{openRef, securedRef, bothRef} {
		got := f.state(ref)
		require.NotZero(t, got.PlanEpoch)
		require.True(t, got.NeedsIPNI)
		require.False(t, got.NeedsIndexing)
	}
	require.Equal(t, pieceOnlySlots, f.ads(open))
	require.Equal(t, map[int]int16{SLOT_PRIVATE_PIECE: ENTRIES_EXPLICIT}, f.ads(secured))
	require.Equal(t, map[int]int16{SLOT_PRIVATE_PIECE: ENTRIES_EXPLICIT, SLOT_PUBLIC_PIECE: ENTRIES_EXPLICIT}, f.ads(both))
}

func TestAdFromLiveRejectsForeignAndUnknownContexts(t *testing.T) {
	pc, err := commcid.DataCommitmentToPieceCidv2(make([]byte, 32), testRawSize)
	require.NoError(t, err)
	other, err := commcid.DataCommitmentToPieceCidv2(append(make([]byte, 31), 1), testRawSize)
	require.NoError(t, err)

	ctx := func(piece cid.Cid, flags types.PdpIpniFlags) []byte {
		b, err := (&types.PdpIpniContext{PieceCID: piece, Flags: flags}).Marshal()
		require.NoError(t, err)
		return b
	}
	pub, err := types.BuildPieceMetadata(false)
	require.NoError(t, err)
	secure, err := types.BuildPieceMetadata(true)
	require.NoError(t, err)
	_, ok := adFromLive(pc, ctx(pc, types.PDP_IPNI_FLAG_PAYLOAD), pub)
	require.True(t, ok)
	_, ok = adFromLive(pc, ctx(pc, types.PDP_IPNI_FLAG_PAYLOAD), nil)
	require.False(t, ok, "public payload metadata is required")
	_, ok = adFromLive(pc, ctx(pc, types.PDP_IPNI_FLAG_PAYLOAD), secure)
	require.False(t, ok, "v1.29.4 used 0x01 for private ads too")
	_, ok = adFromLive(pc, ctx(pc, 0), secure)
	require.True(t, ok)
	_, ok = adFromLive(pc, ctx(pc, 0), pub)
	require.False(t, ok, "public metadata on a private context")
	_, ok = adFromLive(pc, ctx(other, types.PDP_IPNI_FLAG_PAYLOAD), pub)
	require.False(t, ok, "another piece's context")
	_, ok = adFromLive(pc, ctx(pc, contextBitRoot), nil)
	require.False(t, ok, "a root ad has no recoverable entries")
	_, ok = adFromLive(pc, ctx(pc, types.PDP_IPNI_FLAG_PAYLOAD|types.PDP_IPNI_FLAG_ENCRYPTED), nil)
	require.False(t, ok, "a legacy encrypted payload ad")
	_, ok = adFromLive(pc, []byte{0x01}, nil)
	require.False(t, ok, "a malformed context")
}

func TestIntegration_BackfillPagesPastAFullFailureBatch(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))

	for i := 0; i < BACKFILL_BATCH; i++ {
		bad := fmt.Sprintf("0fail-%04d", i)
		ref := f.ref(bad, true, false)
		f.link(1, bad, ref)
	}
	good := pieceCID(t, 1)
	goodRef := f.ref(good, true, false)
	f.link(1, good, goodRef)

	var sweep PlanSweep
	complete, err := sweep.Run(f.ctx, f.db, f.hs)
	require.NoError(t, err)
	require.False(t, complete, "the unreadable piece CIDs are still owed a plan")
	require.NotZero(t, f.state(goodRef).PlanEpoch, "a full page of failures does not hide the next piece")
	require.NotEmpty(t, sweep.failed)

	complete, err = sweep.Run(f.ctx, f.db, f.hs)
	require.NoError(t, err)
	require.False(t, complete)
	require.NotEmpty(t, sweep.failed, "the retry pass does not drop a piece that fails again")
}

func TestIntegration_BackfillSkipsFailedPiecesAndReportsIncomplete(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))

	good := pieceCID(t, 1)
	goodRef := f.ref(good, true, false)
	f.link(1, good, goodRef)

	// A piece CID that cannot be parsed fails every attempt.
	bad := "not-a-piece-cid"
	badRef := f.ref(bad, true, false)
	f.link(1, bad, badRef)

	complete, err := RecordMissingIPNIPlans(f.ctx, f.db, f.hs)
	require.NoError(t, err)
	require.False(t, complete, "a piece that failed is still owed a plan")
	require.NotZero(t, f.state(goodRef).PlanEpoch, "one failing piece does not hold up the others")
	require.Zero(t, f.state(badRef).PlanEpoch)
}

func TestIntegration_BackfillLeavesOptedInAndPendingPiecesAlone(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))
	f.dataSet(2, ptr(true))

	// Opted in and not indexed: the indexing task plans it.
	in := pieceCID(t, 1)
	inRef := f.ref(in, false, true)
	f.link(2, in, inRef)

	// Opted out, but also pending in a data set whose flag is not known yet.
	pending := pieceCID(t, 2)
	pendingRef := f.ref(pending, false, false)
	f.link(1, pending, pendingRef)
	f.pieceAdd(0, pending, pendingRef, "pending-create", false, nil)

	complete, err := RecordMissingIPNIPlans(f.ctx, f.db, f.hs)
	require.NoError(t, err)
	require.True(t, complete, "nothing selectable is left, and the rest are planned as they arrive")
	require.Zero(t, f.state(inRef).PlanEpoch)
	require.Zero(t, f.state(pendingRef).PlanEpoch)
}

func TestIntegration_PlanOptedOutDataSetPlansCreateAndAddPieces(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))
	f.dataSet(2, ptr(true))

	// Create-and-add rows name no data set until it is created, then match on the create hash.
	add := func(piece string, createHash string) int64 {
		ref := f.ref(piece, false, false)
		f.pieceAdd(0, piece, ref, createHash, false, nil)
		return ref
	}
	optedOut := add(pieceCID(t, 1), "create-b")
	optedIn := add(pieceCID(t, 2), "create-c")

	require.NoError(t, PlanOptedOutDataSet(f.ctx, f.db, 1))
	require.NoError(t, PlanOptedOutDataSet(f.ctx, f.db, 2))

	got := f.state(optedOut)
	require.NotZero(t, got.PlanEpoch)
	require.True(t, got.NeedsIPNI)
	require.Equal(t, pieceOnlySlots, f.ads(pieceCID(t, 1)))
	require.Zero(t, f.state(optedIn).PlanEpoch, "an opted-in piece waits for its index")
}

func TestIntegration_PlanOptedOutDataSetIgnoresFinishedAdds(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))

	done := pieceCID(t, 1)
	doneRef := f.ref(done, false, false)
	f.pieceAdd(1, done, doneRef, "done-add", true, ptr(true))

	failed := pieceCID(t, 2)
	failedRef := f.ref(failed, false, false)
	f.pieceAdd(1, failed, failedRef, "failed-add", false, ptr(false))

	// A finished create-and-add still names this data set's create hash.
	created := pieceCID(t, 3)
	createdRef := f.ref(created, false, false)
	f.pieceAdd(0, created, createdRef, "create-b", true, ptr(true))

	live := pieceCID(t, 4)
	liveRef := f.ref(live, false, false)
	f.pieceAdd(1, live, liveRef, "live-add", false, ptr(true))

	require.NoError(t, PlanOptedOutDataSet(f.ctx, f.db, 1))

	require.Zero(t, f.state(doneRef).PlanEpoch)
	require.Zero(t, f.state(failedRef).PlanEpoch)
	require.Zero(t, f.state(createdRef).PlanEpoch)
	require.NotZero(t, f.state(liveRef).PlanEpoch)
	require.Equal(t, pieceOnlySlots, f.ads(live))
}

func TestIntegration_PlanOptedOutDataSetKeepsPlanOfReusedRef(t *testing.T) {
	f := newOptInFixture(t)
	f.dataSet(1, ptr(false))
	f.dataSet(2, ptr(false))
	f.secure(2)

	// The first ref was planned for the public placement. A later upload of the
	// same piece is a new ref, still at epoch 0, linked to a secured data set.
	piece := pieceCID(t, 1)
	planned := f.ref(piece, false, false)
	fresh := f.ref(piece, false, false)
	f.link(1, piece, planned)
	f.link(2, piece, fresh)

	proposed, err := PlanPieceOnly(f.v2(piece), true, false)
	require.NoError(t, err)
	_, err = ReplaceAds(f.ctx, f.db, piece, testPaddedSize, proposed, false, true)
	require.NoError(t, err)
	_, err = f.db.Exec(f.ctx, `UPDATE pdp_piecerefs
		SET ipni_plan_epoch = 0, ipni_epoch = 0, needs_ipni = FALSE
		WHERE id = $1`, fresh)
	require.NoError(t, err)
	before := f.state(planned)

	require.NoError(t, PlanOptedOutDataSet(f.ctx, f.db, 2))

	require.Equal(t, before, f.state(planned), "the stored plan is not replaced")
	require.Equal(t, pieceOnlySlots, f.ads(piece), "the secured link does not change the recorded placement")
	freshState := f.state(fresh)
	require.Equal(t, before.PlanEpoch, freshState.PlanEpoch)
	require.False(t, freshState.NeedsIPNI)
	require.False(t, freshState.NeedsIndexing)
}
