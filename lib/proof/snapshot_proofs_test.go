package proof_test

import (
	"bytes"
	"io"
	randmath "math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/go-state-types/abi"

	"github.com/filecoin-project/curio/lib/proof"
)

const (
	snapshotTestPadded   = abi.PaddedPieceSize(64 << 10)
	snapshotTestLayerIdx = 6
	snapshotTestRawSize  = 40000
)

type snapshotFixture struct {
	raw     []byte
	memtree []byte
	layer   []byte
	root    [proof.NODE_SIZE]byte
}

// newSnapshotFixture builds a piece whose data ends inside section 19; sections 20 to 31 are padding.
func newSnapshotFixture(t *testing.T) snapshotFixture {
	t.Helper()
	raw := make([]byte, snapshotTestRawSize)
	_, err := randmath.New(randmath.NewSource(1)).Read(raw)
	require.NoError(t, err)

	unpadded := snapshotTestPadded.Unpadded()
	padded := io.MultiReader(bytes.NewReader(raw), bytes.NewReader(make([]byte, int(unpadded)-len(raw))))
	memtree, err := proof.BuildSha254Memtree(padded, unpadded)
	require.NoError(t, err)

	leaves := int64(snapshotTestPadded) / proof.NODE_SIZE
	var start int64
	for level := 0; level < snapshotTestLayerIdx; level++ {
		start += (leaves >> level) * proof.NODE_SIZE
	}
	layer := bytes.Clone(memtree[start : start+(leaves>>snapshotTestLayerIdx)*proof.NODE_SIZE])

	f := snapshotFixture{raw: raw, memtree: memtree, layer: layer}
	copy(f.root[:], memtree[len(memtree)-proof.NODE_SIZE:])
	return f
}

func TestSnapshotProofsMatchFullTree(t *testing.T) {
	f := newSnapshotFixture(t)
	leaves := []int64{
		0, 1, 63, // first section
		64,                // second section
		19*64 + 5,         // section the data ends in
		19*64 + 63,        // padding inside that section
		2047,              // last leaf, padding-only section
		5, 19*64 + 6, 100, // sections seen before, out of order
	}

	got, err := proof.SnapshotProofs(t.Context(), bytes.NewReader(f.raw), snapshotTestRawSize, f.root, snapshotTestLayerIdx, f.layer, leaves, 4)
	require.NoError(t, err)
	require.Len(t, got, len(leaves))

	for i, leaf := range leaves {
		want, err := proof.MemtreeProof(f.memtree, leaf)
		require.NoError(t, err)
		require.Equal(t, want, got[i], "leaf %d", leaf)
		require.True(t, proof.VerifyProof(got[i].Leaf, got[i].Proof, f.root, uint64(leaf)), "leaf %d", leaf)
	}
}

func TestSnapshotProofsRejectsLayerThatDoesNotMatchRoot(t *testing.T) {
	f := newSnapshotFixture(t)
	f.layer[len(f.layer)-1] ^= 1

	_, err := proof.SnapshotProofs(t.Context(), bytes.NewReader(f.raw), snapshotTestRawSize, f.root, snapshotTestLayerIdx, f.layer, []int64{0}, 1)
	require.ErrorIs(t, err, proof.ErrSnapshotRoot)
}

func TestSnapshotProofsRejectsDataThatDoesNotMatchLayer(t *testing.T) {
	f := newSnapshotFixture(t)
	sectionBytes := int(abi.PaddedPieceSize(64 * proof.NODE_SIZE).Unpadded())
	f.raw[2*sectionBytes+10] ^= 1

	_, err := proof.SnapshotProofs(t.Context(), bytes.NewReader(f.raw), snapshotTestRawSize, f.root, snapshotTestLayerIdx, f.layer, []int64{2*64 + 1}, 1)
	require.ErrorIs(t, err, proof.ErrSnapshotSection)

	_, err = proof.SnapshotProofs(t.Context(), bytes.NewReader(f.raw), snapshotTestRawSize, f.root, snapshotTestLayerIdx, f.layer, []int64{3 * 64}, 1)
	require.NoError(t, err)
}
