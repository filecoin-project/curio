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

// TransportPieceSecure is a Curio-local IPNI Metadata protocol ID.
// Presence means the piece is in acl-pieces and needs ACL retrieval.
// Not in the multicodec table yet; keep this value stable once ads are published.
const TransportPieceSecure multicodec.Code = 0x3F0001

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

// BuildPieceMetadata encodes gateway HTTP transport Metadata, with PieceSecure when secure.
func BuildPieceMetadata(secure bool) ([]byte, error) {
	protocols := []metadata.Protocol{&metadata.IpfsGatewayHttp{}}
	if secure {
		protocols = append(protocols, &PieceSecure{})
	}
	md := pieceMetadata.New(protocols...)
	b, err := md.MarshalBinary()
	if err != nil {
		return nil, xerrors.Errorf("marshaling piece metadata: %w", err)
	}
	return b, nil
}

// MetadataIsSecure reports whether Metadata includes the PieceSecure protocol.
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

// DecideIPNISecure returns Metadata-secure and private-index flags from
// hash-space membership and an unplaced ACL restriction bit.
func DecideIPNISecure(inOpen, inACL, unplacedRestricted bool) (secureMeta, privateIndex bool) {
	secureMeta = inACL || unplacedRestricted
	if inOpen {
		return secureMeta, false
	}
	if inACL {
		return secureMeta, true
	}
	return secureMeta, unplacedRestricted
}

// PieceAdIsPrivate reports whether the latest IPNI ad for piece should use the
// private index. Metadata PieceSecure wins; legacy ContextID ENCRYPTED is the fallback.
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
