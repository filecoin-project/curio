package types

import (
	"bytes"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/ipni/go-libipni/metadata"
	"github.com/stretchr/testify/require"
)

func TestBuildPieceMetadataRoundTrip(t *testing.T) {
	public, err := BuildPieceMetadata(false)
	require.NoError(t, err)
	gateway, err := metadata.IpfsGatewayHttp{}.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, gateway, public)
	require.False(t, MetadataIsSecure(public))

	secure, err := BuildPieceMetadata(true)
	require.NoError(t, err)
	require.True(t, MetadataIsSecure(secure))
	require.NotEqual(t, public, secure)

	md := pieceMetadata.New()
	require.NoError(t, md.UnmarshalBinary(secure))
	require.NotNil(t, md.Get(metadata.IpfsGatewayHttp{}.ID()))
	require.NotNil(t, md.Get(TransportPieceSecure))
}

func TestMetadataIsSecureRejectsGarbage(t *testing.T) {
	require.False(t, MetadataIsSecure(nil))
	require.False(t, MetadataIsSecure([]byte{}))
	require.False(t, MetadataIsSecure([]byte{0xff, 0xfe, 0xfd}))
}

func TestDecideIPNISecure(t *testing.T) {
	secureMeta, privateIndex := DecideIPNISecure(false, true, false)
	require.True(t, secureMeta)
	require.True(t, privateIndex)

	secureMeta, privateIndex = DecideIPNISecure(true, true, true)
	require.True(t, secureMeta)
	require.False(t, privateIndex)

	secureMeta, privateIndex = DecideIPNISecure(true, false, false)
	require.False(t, secureMeta)
	require.False(t, privateIndex)

	secureMeta, privateIndex = DecideIPNISecure(false, false, true)
	require.True(t, secureMeta)
	require.True(t, privateIndex)

	secureMeta, privateIndex = DecideIPNISecure(false, false, false)
	require.False(t, secureMeta)
	require.False(t, privateIndex)
}

func TestPieceAdIsPrivate(t *testing.T) {
	piece, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)

	secureMD, err := BuildPieceMetadata(true)
	require.NoError(t, err)
	publicMD, err := BuildPieceMetadata(false)
	require.NoError(t, err)
	legacyEncrypted, err := (&PdpIpniContext{
		PieceCID: piece,
		Flags:    PDP_IPNI_FLAG_PAYLOAD | PDP_IPNI_FLAG_ENCRYPTED,
	}).Marshal()
	require.NoError(t, err)
	publicCtx, err := (&PdpIpniContext{
		PieceCID: piece,
		Flags:    PDP_IPNI_FLAG_PAYLOAD,
	}).Marshal()
	require.NoError(t, err)

	require.True(t, PieceAdIsPrivate(secureMD, publicCtx, piece))
	require.True(t, PieceAdIsPrivate(publicMD, legacyEncrypted, piece))
	require.True(t, PieceAdIsPrivate(secureMD, legacyEncrypted, piece))
	require.False(t, PieceAdIsPrivate(publicMD, publicCtx, piece))
	require.False(t, PieceAdIsPrivate(nil, publicCtx, piece))

	otherBytes := append([]byte{0x01, 0x55, 0x00, 4}, bytes.Repeat([]byte{0x42}, 4)...)
	other, err := cid.Cast(otherBytes)
	require.NoError(t, err)
	require.False(t, ContextEncrypted(legacyEncrypted, other))
}
