package indexing

import (
	"bytes"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/ipni/go-libipni/maurl"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/lib/ipniplan"
	"github.com/filecoin-project/curio/lib/urlhelper"
	"github.com/filecoin-project/curio/market/ipni/types"
)

func TestLegacyEncryptedContextByte(t *testing.T) {
	// ipni_legacy_encrypted_context hard-codes this flags byte.
	require.Equal(t, 3, legacyEncryptedContextByte)
	require.Equal(t, types.PDP_IPNI_FLAG_PAYLOAD|types.PDP_IPNI_FLAG_ENCRYPTED, types.PdpIpniFlags(legacyEncryptedContextByte))
}

func TestPlanIPNIStep(t *testing.T) {
	piece, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)
	root, err := cid.Parse("bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi")
	require.NoError(t, err)

	proposed, err := ipniplan.Plan(piece, true, true, root)
	require.NoError(t, err)
	require.Len(t, proposed, 4)

	step := planIPNIStep(proposed, nil)
	require.True(t, step.publish)
	require.True(t, step.again)
	require.Equal(t, proposed[0].ContextID, step.contextID)

	live := make([]contextAd, 0, len(proposed))
	for _, ad := range proposed {
		live = append(live, contextAd{found: true, contextID: ad.ContextID, metadata: ad.Metadata})
	}
	step = planIPNIStep(proposed, live)
	require.True(t, step.noop)

	// Wrong metadata on the payload context is not satisfied; publish that planned ad.
	staleMD, err := types.BuildPieceMetadata(true)
	require.NoError(t, err)
	payload := proposed[2] // Plan appends ACL first, then open: payload is index 2
	require.Equal(t, ipniplan.ENTRIES_PAYLOAD, payload.EntriesKind)
	staleLive := []contextAd{{
		found: true, contextID: payload.ContextID, metadata: staleMD,
	}}
	for _, ad := range proposed {
		if ad.EntriesKind == ipniplan.ENTRIES_PAYLOAD {
			continue
		}
		staleLive = append(staleLive, contextAd{found: true, contextID: ad.ContextID, metadata: ad.Metadata})
	}
	step = planIPNIStep(proposed, staleLive)
	require.True(t, step.publish)
	require.Equal(t, payload.ContextID, step.contextID)
	require.False(t, step.again)

	// A live context not in the plan is removed first.
	extraCtx, err := (&types.PdpIpniContext{
		PieceCID: piece,
		Flags:    types.PDP_IPNI_FLAG_PAYLOAD | types.PDP_IPNI_FLAG_ENCRYPTED,
	}).Marshal()
	require.NoError(t, err)
	privOnly, err := ipniplan.Plan(piece, false, true, root)
	require.NoError(t, err)
	liveExtra := []contextAd{
		{found: true, contextID: extraCtx, metadata: staleMD},
		{found: true, contextID: privOnly[0].ContextID, metadata: privOnly[0].Metadata},
		{found: true, contextID: privOnly[1].ContextID, metadata: privOnly[1].Metadata},
	}
	step = planIPNIStep(privOnly, liveExtra)
	require.False(t, step.publish)
	require.Equal(t, extraCtx, step.contextID)
	require.False(t, step.again)

	// Losing the public copy removes those contexts first.
	bothLive := append([]contextAd{}, live...)
	step = planIPNIStep(privOnly, bothLive)
	require.False(t, step.publish)
	require.True(t, step.again)
	require.True(t, bytes.Equal(step.contextID, proposed[2].ContextID) || bytes.Equal(step.contextID, proposed[3].ContextID))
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
