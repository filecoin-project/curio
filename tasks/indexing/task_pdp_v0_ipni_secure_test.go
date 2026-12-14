package indexing

import (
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

func TestPlanIPNIStep(t *testing.T) {
	live := contextAd{found: true}
	secure := contextAd{found: true, secure: true}
	payload := contextAd{found: true}
	removed := contextAd{found: true, isRm: true}

	// Private piece CID comes before the private root, so another run is still owed.
	step := planIPNIStep(types.IPNIAds{Private: true}, ipniView{})
	require.True(t, step.publish)
	require.Equal(t, adPrivatePiece, step.kind)
	require.True(t, step.private)
	require.True(t, step.again)

	// Public piece CID comes before the 0x0920 payload index.
	step = planIPNIStep(types.IPNIAds{Public: true}, ipniView{})
	require.True(t, step.publish)
	require.Equal(t, adPublicPiece, step.kind)
	require.False(t, step.private)
	require.True(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true, Private: true}, ipniView{})
	require.True(t, step.publish)
	require.Equal(t, adPrivatePiece, step.kind)
	require.True(t, step.again)

	done := ipniView{payload: payload, privatePiece: live, privateRoot: live, publicPiece: live}
	step = planIPNIStep(types.IPNIAds{Public: true, Private: true}, done)
	require.True(t, step.noop)

	// The previous private format reused the payload context with secure metadata.
	// It is not a finished public ad. The private root and public piece CID are already live.
	step = planIPNIStep(types.IPNIAds{Public: true, Private: true}, ipniView{
		payload: secure, privatePiece: live, privateRoot: live, publicPiece: live,
	})
	require.True(t, step.publish)
	require.Equal(t, adPayload, step.kind)
	require.False(t, step.private)
	require.False(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true, Private: true}, ipniView{payload: secure})
	require.True(t, step.publish)
	require.Equal(t, adPrivatePiece, step.kind)
	require.True(t, step.again)

	// Losing the public copy removes that context. The private piece and root are already live.
	step = planIPNIStep(types.IPNIAds{Private: true}, ipniView{payload: payload, privatePiece: live, privateRoot: live})
	require.False(t, step.publish)
	require.Equal(t, adPayload, step.kind)
	require.False(t, step.again)

	step = planIPNIStep(types.IPNIAds{Private: true}, ipniView{payload: secure})
	require.False(t, step.publish)
	require.Equal(t, adPayload, step.kind)
	require.True(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true}, ipniView{privatePiece: live, privateRoot: live})
	require.False(t, step.publish)
	require.Equal(t, adPrivatePiece, step.kind)
	require.True(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true}, ipniView{payload: removed, publicPiece: removed})
	require.True(t, step.publish)
	require.Equal(t, adPublicPiece, step.kind)
}

func TestAnnounceAddressIsStable(t *testing.T) {
	t.Setenv("DEV_CURIO_EXTERNAL_URL", "https://sp.example")
	host, err := urlhelper.GetExternalURL(&config.HTTPConfig{})
	require.NoError(t, err)

	addr, err := urlhelper.FromURLWithPort(host)
	require.NoError(t, err)
	got, err := maurl.ToURL(addr)
	require.NoError(t, err)
	require.Equal(t, "https", got.Scheme)
	require.Equal(t, "sp.example", got.Hostname())
	require.Empty(t, got.Path)

	again, err := urlhelper.FromURLWithPort(host)
	require.NoError(t, err)
	require.Equal(t, addr.String(), again.String())
}
