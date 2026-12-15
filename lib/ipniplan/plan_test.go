package ipniplan

import (
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/market/ipni/types"
)

func TestPlanMembership(t *testing.T) {
	piece, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)
	root, err := cid.Parse("bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi")
	require.NoError(t, err)

	none, err := Plan(piece, false, false, cid.Undef)
	require.NoError(t, err)
	require.Empty(t, none)

	_, err = Plan(piece, false, true, cid.Undef)
	require.Error(t, err)

	priv, err := Plan(piece, false, true, root)
	require.NoError(t, err)
	require.Len(t, priv, 2)
	require.Equal(t, SLOT_PRIVATE_PIECE, priv[0].Slot)
	require.Equal(t, SLOT_PRIVATE_ROOT, priv[1].Slot)
	require.Equal(t, ENTRIES_EXPLICIT, priv[0].EntriesKind)
	require.True(t, types.MetadataIsSecure(priv[0].Metadata))
	require.Equal(t, []byte(piece.Hash()), priv[0].Entries)
	require.Equal(t, []byte(root.Hash()), priv[1].Entries)

	pub, err := Plan(piece, true, false, cid.Undef)
	require.NoError(t, err)
	require.Len(t, pub, 2)
	require.Equal(t, ENTRIES_PAYLOAD, pub[0].EntriesKind)
	require.Equal(t, SLOT_PUBLIC_PIECE, pub[1].Slot)
	require.False(t, types.MetadataIsSecure(pub[0].Metadata))

	both, err := Plan(piece, true, true, root)
	require.NoError(t, err)
	require.Len(t, both, 4)

	require.True(t, adsEqual(priv, priv))
	require.False(t, adsEqual(priv, pub))
	require.True(t, adsEqual([]Ad{priv[1], priv[0]}, priv))
}

func TestIndexNeeded(t *testing.T) {
	piece, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)
	root, err := cid.Parse("bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi")
	require.NoError(t, err)

	pub, err := Plan(piece, true, false, cid.Undef)
	require.NoError(t, err)
	priv, err := Plan(piece, false, true, root)
	require.NoError(t, err)
	both, err := Plan(piece, true, true, root)
	require.NoError(t, err)

	require.True(t, indexNeeded(true, nil, pub))
	require.False(t, indexNeeded(true, pub, pub))
	require.True(t, indexNeeded(false, nil, priv))
	require.False(t, indexNeeded(false, priv, priv))
	// An ACL copy of an already recorded public piece still needs the private index.
	require.True(t, indexNeeded(true, pub, both))
	require.False(t, indexNeeded(true, both, both))
}

func TestContextIDsDiffer(t *testing.T) {
	piece, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)

	payload, err := types.PayloadContextID(piece)
	require.NoError(t, err)
	private, err := PieceContextID(piece)
	require.NoError(t, err)
	rootCtx, err := RootContextID(piece)
	require.NoError(t, err)
	pubPiece, err := PublicPieceContextID(piece)
	require.NoError(t, err)

	require.NotEqual(t, payload, private)
	require.NotEqual(t, private, rootCtx)
	require.NotEqual(t, payload, pubPiece)
	require.Equal(t, byte(types.PDP_IPNI_FLAG_PAYLOAD), payload[0])
	require.Equal(t, byte(0), private[0])
	require.Equal(t, byte(contextBitRoot), rootCtx[0])
	require.Equal(t, byte(types.PDP_IPNI_FLAG_PAYLOAD|contextBitPublicPiece), pubPiece[0])
}
