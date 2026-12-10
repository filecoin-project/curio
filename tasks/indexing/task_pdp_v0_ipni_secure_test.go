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

func TestPieceSecureFromSpaces(t *testing.T) {
	pcid, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)

	task := &PDPV0IPNITask{spaces: stubSpaces{inOpen: false, inACL: true}}
	secureMeta, privateIndex, unplaced, err := task.pieceSecure(context.Background(), pcid)
	require.NoError(t, err)
	require.False(t, unplaced)
	require.True(t, secureMeta)
	require.True(t, privateIndex)

	task.spaces = stubSpaces{inOpen: true, inACL: true}
	secureMeta, privateIndex, unplaced, err = task.pieceSecure(context.Background(), pcid)
	require.NoError(t, err)
	require.False(t, unplaced)
	require.True(t, secureMeta)
	require.False(t, privateIndex)

	task.spaces = stubSpaces{inOpen: true, inACL: false}
	secureMeta, privateIndex, unplaced, err = task.pieceSecure(context.Background(), pcid)
	require.NoError(t, err)
	require.False(t, unplaced)
	require.False(t, secureMeta)
	require.False(t, privateIndex)

	task.spaces = stubSpaces{}
	_, _, unplaced, err = task.pieceSecure(context.Background(), pcid)
	require.NoError(t, err)
	require.True(t, unplaced)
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
