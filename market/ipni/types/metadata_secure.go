package types

import (
	"bytes"
	"fmt"
	"io"

	"github.com/ipfs/go-cid"
	"github.com/ipni/go-libipni/metadata"
	"github.com/multiformats/go-multicodec"
	"github.com/multiformats/go-varint"
	"golang.org/x/xerrors"
)

// TransportPieceSecure is the IPNI Metadata protocol for a private piece advertisement.
// It is transport-ipfs-gateway-http (0x0920) plus 2. Not in the multicodec table.
// Presence means the provider has the piece at the ACL endpoint (/download), not on /ipfs/.
// Keep this value stable once ads are published.
const TransportPieceSecure multicodec.Code = 0x0922

var (
	pieceSecureBytes           = append(varint.ToUvarint(uint64(TransportPieceSecure)), pieceSecurePayloadLenBytes...)
	pieceSecurePayloadLenBytes = varint.ToUvarint(0)

	// pieceMetadata is Default plus the secure protocol so unmarshal recognizes it.
	pieceMetadata = metadata.Default.WithProtocol(TransportPieceSecure, func() metadata.Protocol {
		return &PieceSecure{}
	})

	_ metadata.Protocol = (*PieceSecure)(nil)
)

// PieceSecure is IPNI Metadata that marks a piece as acl-pieces / ACL retrieval.
// The payload is empty; presence of the protocol is the signal.
type PieceSecure struct{}

func (PieceSecure) ID() multicodec.Code {
	return TransportPieceSecure
}

func (PieceSecure) MarshalBinary() ([]byte, error) {
	return pieceSecureBytes, nil
}

func (p *PieceSecure) UnmarshalBinary(data []byte) error {
	if !bytes.Equal(data, pieceSecureBytes) {
		return fmt.Errorf("transport ID does not match piece-secure")
	}
	return nil
}

func (PieceSecure) ReadFrom(r io.Reader) (n int64, err error) {
	wantLen := len(pieceSecureBytes)
	buf := make([]byte, wantLen)
	read, err := r.Read(buf)
	bRead := int64(read)
	if err != nil {
		return bRead, err
	}
	if wantLen != read {
		return bRead, fmt.Errorf("expected %d readable bytes but read %d", wantLen, read)
	}
	if !bytes.Equal(pieceSecureBytes, buf) {
		return bRead, fmt.Errorf("transport ID does not match piece-secure")
	}
	return bRead, nil
}

// BuildPieceMetadata encodes retrieval Metadata for one piece advertisement.
// Public payload ads use transport-ipfs-gateway-http (0x0920). A private piece
// ad uses 0x0922 and does not include 0x0920. ContextID does not carry a secure flag.
func BuildPieceMetadata(secure bool) ([]byte, error) {
	var protocol metadata.Protocol = metadata.IpfsGatewayHttp{}
	if secure {
		protocol = &PieceSecure{}
	}
	md := pieceMetadata.New(protocol)
	b, err := md.MarshalBinary()
	if err != nil {
		return nil, xerrors.Errorf("marshaling piece metadata: %w", err)
	}
	return b, nil
}

// MetadataIsSecure reports whether Metadata includes the 0x0922 protocol.
// Malformed Metadata is not secure.
func MetadataIsSecure(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	md := pieceMetadata.New()
	if err := md.UnmarshalBinary(b); err != nil {
		return false
	}
	return md.Get(TransportPieceSecure) != nil
}

// IPNIAds is the set of PDP v0 advertisements a placed piece should have.
// Public and Private use different ContextIDs, so a removal of one leaves the other.
type IPNIAds struct {
	Public  bool
	Private bool
}

// DecideIPNIAds chooses advertisements from hash-space membership.
// A piece in both open-pieces and acl-pieces gets both. The caller has already
// established that placement has run; an unplaced piece is not decided here.
func DecideIPNIAds(inOpen, inACL bool) IPNIAds {
	return IPNIAds{Public: inOpen, Private: inACL}
}

// PieceAdIsPrivate reports whether the latest IPNI ad for piece should use the
// private index. 0x0922 Metadata wins; legacy ContextID ENCRYPTED is the fallback.
func PieceAdIsPrivate(adMetadata, contextID []byte, piece cid.Cid) bool {
	return MetadataIsSecure(adMetadata) || ContextEncrypted(contextID, piece)
}

// ContextEncrypted reports whether contextID is piece's PDP context with the encrypted flag set.
func ContextEncrypted(contextID []byte, piece cid.Cid) bool {
	var pi PdpIpniContext
	if err := pi.Unmarshal(contextID); err != nil {
		return false
	}
	return pi.Encrypted() && pi.PieceCID.Equals(piece)
}
