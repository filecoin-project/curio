// Package ipniplan maps hash-space membership to the advertisements a piece should have.
// Placement records the proposed ads; the IPNI task publishes the recorded set.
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

// Chunk slots are ipni_chunks.chunk_num for explicit one-hash ads.
// Serve and the IPNI UI follow a chain by chunk_num ± 1 within one is_pdp value.
// The public payload chain starts at 0 (is_pdp false) and is contiguous.
// Each explicit ad is one is_pdp chunk: private piece at 10, private root at 20,
// public piece at 30. Numbers missing between those slots are the gap that keeps
// the chains apart. An absent chunk_num is not a dropped or corrupt chunk.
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

// Plan builds the proposed advertisements for membership.
// piece is the piece CID v2. root is required when inACL; the caller has already read it.
// An empty slice means the piece should have no ads.
func Plan(piece cid.Cid, inOpen, inACL bool, root cid.Cid) ([]Ad, error) {
	var out []Ad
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
		out = append(out, Ad{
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
		out = append(out, Ad{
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
		out = append(out, Ad{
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
		out = append(out, Ad{
			ContextID:   pubPieceCtx,
			Metadata:    pieceMD,
			Slot:        SLOT_PUBLIC_PIECE,
			EntriesKind: ENTRIES_EXPLICIT,
			Entries:     []byte(piece.Hash()),
		})
	}
	return out, nil
}

// PlanPieceOnly builds the proposed advertisements that name the piece CID and
// nothing inside it. It needs neither the block index nor the CAR root, so it
// serves pieces whose data sets lack withIPFSIndexing and pieces that are not CARs.
// An empty slice means the piece should have no ads.
func PlanPieceOnly(piece cid.Cid, inOpen, inACL bool) ([]Ad, error) {
	var out []Ad
	if inACL {
		privMD, err := types.BuildPieceMetadata(true)
		if err != nil {
			return nil, err
		}
		pieceCtx, err := PieceContextID(piece)
		if err != nil {
			return nil, err
		}
		out = append(out, Ad{
			ContextID:   pieceCtx,
			Metadata:    privMD,
			Slot:        SLOT_PRIVATE_PIECE,
			EntriesKind: ENTRIES_EXPLICIT,
			Entries:     []byte(piece.Hash()),
		})
	}
	if inOpen {
		pieceMD, err := metadata.FilecoinPieceHttp{}.MarshalBinary()
		if err != nil {
			return nil, xerrors.Errorf("marshaling public piece metadata: %w", err)
		}
		pubPieceCtx, err := PublicPieceContextID(piece)
		if err != nil {
			return nil, err
		}
		out = append(out, Ad{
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

// ExplicitMultihash returns the multihash stored on an ENTRIES_EXPLICIT ad.
func ExplicitMultihash(entries []byte) (multihash.Multihash, error) {
	if len(entries) == 0 {
		return nil, xerrors.Errorf("explicit IPNI entries are empty")
	}
	return multihash.Cast(entries)
}
