package types

import (
	"github.com/ipfs/go-cid"
	"golang.org/x/xerrors"
)

type PdpIpniFlags uint8

const (
	// Bit 0 preserves the legacy 0/1 payload encoding.
	PDP_IPNI_FLAG_PAYLOAD   PdpIpniFlags = 1 << 0
	PDP_IPNI_FLAG_ENCRYPTED PdpIpniFlags = 1 << 1
	// PDP_IPNI_FLAG_ROOT marks an advertisement whose entry is a root, not the piece CID.
	PDP_IPNI_FLAG_ROOT PdpIpniFlags = 1 << 2
	// PDP_IPNI_FLAG_PIECE marks the public piece-CID advertisement. Combined with
	// PDP_IPNI_FLAG_PAYLOAD so it stays distinct from the payload-index context.
	PDP_IPNI_FLAG_PIECE PdpIpniFlags = 1 << 3
)

// PdpIpniContext is used to generate the context bytes for PDP IPNI ads
type PdpIpniContext struct {
	// PieceCID is piece CID V2
	PieceCID cid.Cid

	Flags PdpIpniFlags
}

// Payload reports whether the ad indexes payload blocks rather than the piece itself.
func (p *PdpIpniContext) Payload() bool {
	return p.Flags&PDP_IPNI_FLAG_PAYLOAD != 0
}

func (p *PdpIpniContext) Encrypted() bool {
	return p.Flags&PDP_IPNI_FLAG_ENCRYPTED != 0
}

// PayloadContextID is the public payload advertisement's ContextID.
// It is the payload flag plus the piece CID. Removing this context leaves a
// piece-context advertisement in place. The caller passes a piece CID v2.
func PayloadContextID(piece cid.Cid) ([]byte, error) {
	return (&PdpIpniContext{PieceCID: piece, Flags: PDP_IPNI_FLAG_PAYLOAD}).Marshal()
}

// PieceContextID is the private piece advertisement's ContextID.
// Flags are 0, so it is neither the payload context nor a legacy encrypted
// context. Removing this context leaves a payload-context advertisement in
// place. The caller passes a piece CID v2.
func PieceContextID(piece cid.Cid) ([]byte, error) {
	return (&PdpIpniContext{PieceCID: piece}).Marshal()
}

// PrivateRootContextID is the private root advertisement's ContextID.
// The caller passes the piece CID v2. The entry is the CAR root, not this piece CID.
func PrivateRootContextID(piece cid.Cid) ([]byte, error) {
	return (&PdpIpniContext{PieceCID: piece, Flags: PDP_IPNI_FLAG_ROOT}).Marshal()
}

// PublicPieceContextID is the public piece-CID advertisement's ContextID.
// The caller passes the piece CID v2. The payload index stays the 0x0920 download ad.
func PublicPieceContextID(piece cid.Cid) ([]byte, error) {
	return (&PdpIpniContext{PieceCID: piece, Flags: PDP_IPNI_FLAG_PAYLOAD | PDP_IPNI_FLAG_PIECE}).Marshal()
}

// Marshal encodes the PdpIpniContext as one flags byte followed by the PieceCID bytes.
func (p *PdpIpniContext) Marshal() ([]byte, error) {
	pBytes := p.PieceCID.Bytes()
	if len(pBytes) > 63 {
		return nil, xerrors.Errorf("piece CID byte length exceeds 63")
	}
	return append([]byte{byte(p.Flags)}, pBytes...), nil
}

// Unmarshal decodes the PieceCID and preserves all flags, including unknown bits.
func (p *PdpIpniContext) Unmarshal(b []byte) error {
	if len(b) > 64 {
		return xerrors.Errorf("byte length exceeds 64")
	}
	if len(b) < 2 {
		return xerrors.Errorf("byte length is less than 2")
	}
	pcid, err := cid.Cast(b[1:])
	if err != nil {
		return err
	}

	p.PieceCID = pcid
	p.Flags = PdpIpniFlags(b[0])

	return nil
}
