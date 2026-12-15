// Package ipniplan maps hash-space membership to the advertisements a piece should have.
// Placement writes the resulting specs; the IPNI task only publishes them.
package ipniplan

import (
	"github.com/ipfs/go-cid"
	"github.com/ipni/go-libipni/metadata"
	"github.com/multiformats/go-multihash"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/market/ipni/types"
)

// Entries kinds stored on pdp_ipni_ad.entries_kind.
const (
	ENTRIES_PAYLOAD  int16 = 1
	ENTRIES_EXPLICIT int16 = 2
)

// Chunk slots for explicit one-hash ads. They stay far from the payload chain on slot 0
// so serve does not join the chains.
const (
	SLOT_PRIVATE_PIECE = 10
	SLOT_PRIVATE_ROOT  = 20
	SLOT_PUBLIC_PIECE  = 30
)

// Context identity bits inside PdpIpniContext.Flags for ads that are not the
// shipped payload (0x01) or piece (0x00) contexts. These bits are opaque identities,
// not folder names.
const (
	contextBitRoot        types.PdpIpniFlags = 1 << 2
	contextBitPublicPiece types.PdpIpniFlags = 1 << 3
)

// Spec is one advertisement the publisher should have live for a piece.
type Spec struct {
	ContextID   []byte
	Metadata    []byte
	Slot        int
	EntriesKind int16
	Entries     []byte // one multihash when EntriesKind is ENTRIES_EXPLICIT
}

// Plan builds the advertisement specs for membership.
// piece is the piece CID v2. root is required when inACL; the caller has already read it.
// An empty slice means the piece should have no live ads.
func Plan(piece cid.Cid, inOpen, inACL bool, root cid.Cid) ([]Spec, error) {
	var out []Spec
	if inACL {
		if !root.Defined() {
			return nil, xerrors.Errorf("CAR root is required for an acl-pieces plan of %s", piece)
		}
		privMD, err := types.BuildPieceMetadata(true)
		if err != nil {
			return nil, err
		}
		pieceCtx, err := PieceContextID(piece)
		if err != nil {
			return nil, err
		}
		out = append(out, Spec{
			ContextID:   pieceCtx,
			Metadata:    privMD,
			Slot:        SLOT_PRIVATE_PIECE,
			EntriesKind: ENTRIES_EXPLICIT,
			Entries:     []byte(piece.Hash()),
		})
		rootCtx, err := RootContextID(piece)
		if err != nil {
			return nil, err
		}
		out = append(out, Spec{
			ContextID:   rootCtx,
			Metadata:    privMD,
			Slot:        SLOT_PRIVATE_ROOT,
			EntriesKind: ENTRIES_EXPLICIT,
			Entries:     []byte(root.Hash()),
		})
	}
	if inOpen {
		pubMD, err := types.BuildPieceMetadata(false)
		if err != nil {
			return nil, err
		}
		payloadCtx, err := types.PayloadContextID(piece)
		if err != nil {
			return nil, err
		}
		out = append(out, Spec{
			ContextID:   payloadCtx,
			Metadata:    pubMD,
			Slot:        0,
			EntriesKind: ENTRIES_PAYLOAD,
		})
		pieceMD, err := metadata.FilecoinPieceHttp{}.MarshalBinary()
		if err != nil {
			return nil, xerrors.Errorf("marshaling public piece metadata: %w", err)
		}
		pubPieceCtx, err := PublicPieceContextID(piece)
		if err != nil {
			return nil, err
		}
		out = append(out, Spec{
			ContextID:   pubPieceCtx,
			Metadata:    pieceMD,
			Slot:        SLOT_PUBLIC_PIECE,
			EntriesKind: ENTRIES_EXPLICIT,
			Entries:     []byte(piece.Hash()),
		})
	}
	return out, nil
}

// PieceContextID is the shipped private piece advertisement ContextID (flags 0).
func PieceContextID(piece cid.Cid) ([]byte, error) {
	return (&types.PdpIpniContext{PieceCID: piece}).Marshal()
}

// RootContextID is the private CAR-root advertisement ContextID.
func RootContextID(piece cid.Cid) ([]byte, error) {
	return (&types.PdpIpniContext{PieceCID: piece, Flags: contextBitRoot}).Marshal()
}

// PublicPieceContextID is the public piece-CID advertisement ContextID.
func PublicPieceContextID(piece cid.Cid) ([]byte, error) {
	return (&types.PdpIpniContext{PieceCID: piece, Flags: types.PDP_IPNI_FLAG_PAYLOAD | contextBitPublicPiece}).Marshal()
}

// ExplicitMultihash returns the stored multihash from an ENTRIES_EXPLICIT spec.
func ExplicitMultihash(entries []byte) (multihash.Multihash, error) {
	if len(entries) == 0 {
		return nil, xerrors.Errorf("explicit IPNI entries are empty")
	}
	return multihash.Cast(entries)
}
