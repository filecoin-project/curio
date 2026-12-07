package proof

import (
	"bytes"
	"context"
	"errors"
	"io"

	pool "github.com/libp2p/go-buffer-pool"
	"golang.org/x/sync/errgroup"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/go-state-types/abi"

	"github.com/filecoin-project/lotus/storage/pipeline/lib/nullreader"
)

// ErrSnapshotRoot means the snapshot layer is malformed or does not hash to the piece commitment.
var ErrSnapshotRoot = errors.New("snapshot layer does not match the piece commitment")

// ErrSnapshotSection means a section of piece data does not hash to its snapshot node.
var ErrSnapshotSection = errors.New("piece data does not match the snapshot layer")

// snapshotSection is one snapshot node and the positions in leaves that fall under it.
type snapshotSection struct {
	node  int64
	slots []int
}

// SnapshotProofs returns one inclusion proof per entry of leaves, in order, for the
// piece whose commitment is root. layer is the full snapshot layer at layerIdx as
// concatenated nodes, and data is the raw piece of rawSize bytes. Each section that
// holds a requested leaf is read once, at most parallelism sections at a time.
func SnapshotProofs(ctx context.Context, data io.ReaderAt, rawSize uint64, root [NODE_SIZE]byte, layerIdx int, layer []byte, leaves []int64, parallelism int) ([]*RawMerkleProof, error) {
	nodes := int64(len(layer)) / NODE_SIZE
	if len(layer) == 0 || len(layer)%NODE_SIZE != 0 || nodes&(nodes-1) != 0 {
		return nil, xerrors.Errorf("%w: %d bytes is not a complete layer", ErrSnapshotRoot, len(layer))
	}

	byNode := make(map[int64]int)
	var sections []snapshotSection
	for slot, leaf := range leaves {
		if leaf < 0 || leaf >= nodes<<layerIdx {
			return nil, xerrors.Errorf("leaf %d is outside the piece", leaf)
		}
		node := leaf >> layerIdx
		i, ok := byNode[node]
		if !ok {
			i = len(sections)
			byNode[node] = i
			sections = append(sections, snapshotSection{node: node})
		}
		sections[i].slots = append(sections[i].slots, slot)
	}

	upper, err := BuildSha254MemtreeFromSnapshot(layer)
	if err != nil {
		return nil, xerrors.Errorf("building snapshot tree: %w", err)
	}
	defer pool.Put(upper)
	if !bytes.Equal(upper[len(upper)-NODE_SIZE:], root[:]) {
		return nil, ErrSnapshotRoot
	}

	out := make([]*RawMerkleProof, len(leaves))
	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(max(parallelism, 1))
	for _, s := range sections {
		eg.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return sectionProofs(data, rawSize, layerIdx, layer, upper, s, leaves, out)
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// sectionProofs fills out[slot] for every slot of s from one read of its section.
func sectionProofs(data io.ReaderAt, rawSize uint64, layerIdx int, layer, upper []byte, s snapshotSection, leaves []int64, out []*RawMerkleProof) error {
	params := ComputeCacheProofParams(layerIdx, s.node<<layerIdx)

	present := min(params.SectionLength, max(int64(rawSize)-params.SectionOffset, 0))
	r := io.MultiReader(
		io.NewSectionReader(data, params.SectionOffset, present),
		nullreader.NewNullReader(abi.UnpaddedPieceSize(params.SectionLength-present)),
	)
	memtree, err := BuildSha254Memtree(r, params.SubrootSize.Unpadded())
	if err != nil {
		return xerrors.Errorf("reading section %d: %w", s.node, err)
	}
	defer pool.Put(memtree)

	if !bytes.Equal(memtree[len(memtree)-NODE_SIZE:], layer[s.node*NODE_SIZE:(s.node+1)*NODE_SIZE]) {
		return xerrors.Errorf("%w: section %d", ErrSnapshotSection, s.node)
	}

	upperProof, err := MemtreeProof(upper, s.node)
	if err != nil {
		return xerrors.Errorf("proving snapshot node %d: %w", s.node, err)
	}
	for _, slot := range s.slots {
		sub, err := MemtreeProof(memtree, leaves[slot]-params.StartLeaf)
		if err != nil {
			return xerrors.Errorf("proving leaf %d: %w", leaves[slot], err)
		}
		out[slot] = CombineSplitProofs(sub, upperProof)
	}
	return nil
}
