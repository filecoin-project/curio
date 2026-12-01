package indexing

import (
	"context"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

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
	secureMeta, privateIndex, err := task.pieceSecure(context.Background(), pcid, 1)
	require.NoError(t, err)
	require.True(t, secureMeta)
	require.True(t, privateIndex)

	task.spaces = stubSpaces{inOpen: true, inACL: true}
	secureMeta, privateIndex, err = task.pieceSecure(context.Background(), pcid, 1)
	require.NoError(t, err)
	require.True(t, secureMeta)
	require.False(t, privateIndex)

	task.spaces = stubSpaces{inOpen: true, inACL: false}
	secureMeta, privateIndex, err = task.pieceSecure(context.Background(), pcid, 1)
	require.NoError(t, err)
	require.False(t, secureMeta)
	require.False(t, privateIndex)
}
