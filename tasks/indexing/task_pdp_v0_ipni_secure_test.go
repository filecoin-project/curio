package indexing

import (
	"bytes"
	"context"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/ipni/go-libipni/maurl"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/lib/urlhelper"
	"github.com/filecoin-project/curio/market/ipni/types"
)

type stubSpaces struct {
	inOpen, inACL bool
	err           error
}

func (s stubSpaces) PieceInSpaces(context.Context, cid.Cid) (bool, bool, error) {
	return s.inOpen, s.inACL, s.err
}

func TestLegacyEncryptedContextByte(t *testing.T) {
	// ipni_legacy_encrypted_context hard-codes this flags byte.
	require.Equal(t, 3, legacyEncryptedContextByte)
	require.Equal(t, types.PDP_IPNI_FLAG_PAYLOAD|types.PDP_IPNI_FLAG_ENCRYPTED, types.PdpIpniFlags(legacyEncryptedContextByte))
}

func TestPieceAdsFromSpaces(t *testing.T) {
	pcid, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)

	task := &PDPV0IPNITask{spaces: stubSpaces{inOpen: false, inACL: true}}
	ads, unplaced, err := task.pieceAds(context.Background(), pcid)
	require.NoError(t, err)
	require.False(t, unplaced)
	require.Equal(t, types.IPNIAds{Private: true}, ads)

	task.spaces = stubSpaces{inOpen: true, inACL: true}
	ads, unplaced, err = task.pieceAds(context.Background(), pcid)
	require.NoError(t, err)
	require.False(t, unplaced)
	require.Equal(t, types.IPNIAds{Public: true, Private: true}, ads)

	task.spaces = stubSpaces{inOpen: true, inACL: false}
	ads, unplaced, err = task.pieceAds(context.Background(), pcid)
	require.NoError(t, err)
	require.False(t, unplaced)
	require.Equal(t, types.IPNIAds{Public: true}, ads)

	task.spaces = stubSpaces{}
	_, unplaced, err = task.pieceAds(context.Background(), pcid)
	require.NoError(t, err)
	require.True(t, unplaced)
}

func TestPlanPieceAnnouncements(t *testing.T) {
	piece, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)
	publicCtx, err := types.PayloadContextID(piece)
	require.NoError(t, err)
	privateCtx, err := types.PieceContextID(piece)
	require.NoError(t, err)
	publicMD, err := types.BuildPieceMetadata(false)
	require.NoError(t, err)
	privateMD, err := types.BuildPieceMetadata(true)
	require.NoError(t, err)
	legacy, err := (&types.PdpIpniContext{
		PieceCID: piece,
		Flags:    types.PDP_IPNI_FLAG_PAYLOAD | types.PDP_IPNI_FLAG_ENCRYPTED,
	}).Marshal()
	require.NoError(t, err)

	both := types.IPNIAds{Public: true, Private: true}
	publicLive := livePieceAd{ContextID: publicCtx, Metadata: publicMD}
	privateLive := livePieceAd{ContextID: privateCtx, Metadata: privateMD}
	privateOnPayload := livePieceAd{ContextID: publicCtx, Metadata: privateMD}

	plans, err := planPieceAnnouncements(piece, both, nil)
	require.NoError(t, err)
	require.Equal(t, []plannedAd{
		{contextID: privateCtx, secure: true},
		{contextID: publicCtx},
	}, plans)
	require.False(t, bytes.Equal(plans[0].contextID, plans[1].contextID))

	plans, err = planPieceAnnouncements(piece, both, []livePieceAd{publicLive})
	require.NoError(t, err)
	require.Equal(t, []plannedAd{{contextID: privateCtx, secure: true}}, plans)

	plans, err = planPieceAnnouncements(piece, both, []livePieceAd{publicLive, privateLive})
	require.NoError(t, err)
	require.Empty(t, plans)

	plans, err = planPieceAnnouncements(piece, types.IPNIAds{Public: true}, []livePieceAd{publicLive, privateLive})
	require.NoError(t, err)
	require.Equal(t, []plannedAd{{contextID: privateCtx, remove: true, secure: true}}, plans)

	plans, err = planPieceAnnouncements(piece, types.IPNIAds{Private: true}, []livePieceAd{publicLive, privateLive})
	require.NoError(t, err)
	require.Equal(t, []plannedAd{{contextID: publicCtx, remove: true}}, plans)

	plans, err = planPieceAnnouncements(piece, types.IPNIAds{Private: true}, []livePieceAd{privateOnPayload})
	require.NoError(t, err)
	require.Equal(t, []plannedAd{
		{contextID: privateCtx, secure: true},
		{contextID: publicCtx, remove: true},
	}, plans)

	plans, err = planPieceAnnouncements(piece, both, []livePieceAd{privateOnPayload})
	require.NoError(t, err)
	require.Equal(t, []plannedAd{
		{contextID: privateCtx, secure: true},
		{contextID: publicCtx},
	}, plans)

	plans, err = planPieceAnnouncements(piece, types.IPNIAds{Private: true}, []livePieceAd{{ContextID: legacy, Metadata: publicMD}})
	require.NoError(t, err)
	require.Equal(t, []plannedAd{
		{contextID: legacy, remove: true},
		{contextID: privateCtx, secure: true},
	}, plans)

	removedPublic := publicLive
	removedPublic.IsRm = true
	plans, err = planPieceAnnouncements(piece, types.IPNIAds{Public: true}, []livePieceAd{removedPublic})
	require.NoError(t, err)
	require.Equal(t, []plannedAd{{contextID: publicCtx}}, plans)
}

func TestPrivateAnnounceUsesDownloadPath(t *testing.T) {
	t.Setenv("DEV_CURIO_EXTERNAL_URL", "https://sp.example")
	host, err := urlhelper.GetExternalURL(&config.HTTPConfig{})
	require.NoError(t, err)

	announce := *host
	announce.Path = privatePieceHTTPPath
	addr, err := urlhelper.FromURLWithPort(&announce)
	require.NoError(t, err)
	got, err := maurl.ToURL(addr)
	require.NoError(t, err)
	require.Equal(t, "https", got.Scheme)
	require.Equal(t, "sp.example", got.Hostname())
	require.Equal(t, "/download", got.Path)

	public, err := urlhelper.FromURLWithPort(host)
	require.NoError(t, err)
	publicURL, err := maurl.ToURL(public)
	require.NoError(t, err)
	require.Equal(t, "", publicURL.Path)
	require.NotEqual(t, public.String(), addr.String())
}
