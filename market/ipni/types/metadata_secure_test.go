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
	require.Nil(t, md.Get(metadata.IpfsGatewayHttp{}.ID()))
	require.NotNil(t, md.Get(TransportPieceSecure))
}

func TestMetadataIsSecureRejectsGarbage(t *testing.T) {
	require.False(t, MetadataIsSecure(nil))
	require.False(t, MetadataIsSecure([]byte{}))
	require.False(t, MetadataIsSecure([]byte{0xff, 0xfe, 0xfd}))
}

func TestDecideIPNIAds(t *testing.T) {
	require.Equal(t, IPNIAds{Private: true}, DecideIPNIAds(false, true))
	require.Equal(t, IPNIAds{Public: true, Private: true}, DecideIPNIAds(true, true))
	require.Equal(t, IPNIAds{Public: true}, DecideIPNIAds(true, false))
	require.Equal(t, IPNIAds{}, DecideIPNIAds(false, false))
}

func TestPayloadAndPieceContextIDsDiffer(t *testing.T) {
	piece, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)

	payload, err := PayloadContextID(piece)
	require.NoError(t, err)
	private, err := PieceContextID(piece)
	require.NoError(t, err)
	require.NotEqual(t, payload, private)
	require.Equal(t, byte(PDP_IPNI_FLAG_PAYLOAD), payload[0])
	require.Equal(t, byte(0), private[0])
	require.False(t, ContextEncrypted(payload, piece))
	require.False(t, ContextEncrypted(private, piece))

	privRoot, err := PrivateRootContextID(piece)
	require.NoError(t, err)
	pubPiece, err := PublicPieceContextID(piece)
	require.NoError(t, err)
	require.Equal(t, byte(PDP_IPNI_FLAG_ROOT), privRoot[0])
	require.Equal(t, byte(PDP_IPNI_FLAG_PAYLOAD|PDP_IPNI_FLAG_PIECE), pubPiece[0])
	require.NotEqual(t, payload, pubPiece)
	require.NotEqual(t, private, privRoot)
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
