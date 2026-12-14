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

	step := planIPNIStep(types.IPNIAds{Private: true}, contextAd{}, contextAd{})
	require.True(t, step.publish)
	require.True(t, step.private)
	require.False(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true}, contextAd{}, contextAd{})
	require.True(t, step.publish)
	require.False(t, step.private)
	require.False(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true, Private: true}, contextAd{}, contextAd{})
	require.True(t, step.publish)
	require.True(t, step.private)
	require.True(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true, Private: true}, payload, live)
	require.True(t, step.noop)

	// The previous private format reused the payload context with secure metadata.
	// It is not a finished public ad, including when the piece is already in both spaces.
	step = planIPNIStep(types.IPNIAds{Public: true, Private: true}, secure, live)
	require.True(t, step.publish)
	require.False(t, step.private)
	require.False(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true, Private: true}, secure, contextAd{})
	require.True(t, step.publish)
	require.True(t, step.private)
	require.True(t, step.again)

	// Losing the public copy removes that context instead of confirming the private ad and stopping.
	step = planIPNIStep(types.IPNIAds{Private: true}, payload, live)
	require.False(t, step.publish)
	require.False(t, step.private)
	require.False(t, step.again)

	step = planIPNIStep(types.IPNIAds{Private: true}, secure, contextAd{})
	require.False(t, step.publish)
	require.False(t, step.private)
	require.True(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true}, contextAd{}, live)
	require.False(t, step.publish)
	require.True(t, step.private)
	require.True(t, step.again)

	step = planIPNIStep(types.IPNIAds{Public: true}, removed, removed)
	require.True(t, step.publish)
	require.False(t, step.private)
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
