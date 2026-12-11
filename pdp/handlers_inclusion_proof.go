package pdp

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/go-chi/chi/v5"
	"github.com/ipfs/go-cid"
	pool "github.com/libp2p/go-buffer-pool"
	"golang.org/x/xerrors"

	commcid "github.com/filecoin-project/go-fil-commcid"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/filecoin-project/go-padreader"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/filecoin-project/curio/lib/commcidv2"
	"github.com/filecoin-project/curio/lib/proof"
	"github.com/filecoin-project/curio/lib/storiface"
	"github.com/filecoin-project/curio/market/indexstore"

	"github.com/filecoin-project/lotus/storage/pipeline/lib/nullreader"
)

const (
	INCLUSION_PROOF_MAX_LEAVES    = 64
	INCLUSION_PROOF_MAX_BODY      = 4 << 10
	INCLUSION_PROOF_MAX_REQUESTS  = 8
	INCLUSION_PROOF_SECTION_READS = 8
	// Must equal pdpv0.PaddedReadSize, which the save-cache task builds the layer with.
	INCLUSION_PROOF_SECTION_SIZE = 4 << 20
)

const (
	INCLUSION_PROOF_INVALID_REQUEST    = "invalid_request"
	INCLUSION_PROOF_NOT_FOUND          = "not_found"
	INCLUSION_PROOF_BLOCKED            = "blocked"
	INCLUSION_PROOF_NOT_READY          = "witness_not_ready"
	INCLUSION_PROOF_READ_FAILED        = "read_failed"
	INCLUSION_PROOF_DENYLIST_NOT_READY = "denylist_not_ready"
	INCLUSION_PROOF_TOO_MANY_REQUESTS  = "too_many_requests"
)

var errWitnessNotReady = errors.New("witness cache is not ready")

type WitnessPieceReader interface {
	HasPiece(ctx context.Context, pc cid.Cid) (bool, error)
	// ReadPiece returns a nil reader for a missing piece.
	ReadPiece(ctx context.Context, pc cid.Cid, rawSize int64) (storiface.Reader, error)
}

type WitnessCache interface {
	GetPDPLayer(ctx context.Context, pieceCidV2 cid.Cid, layerIdx int) ([]indexstore.NodeDigest, error)
}

type WitnessDenylist interface {
	IsDenied(c cid.Cid) (denied bool, ready bool)
}

type inclusionProofsRequest struct {
	LeafIndices []*uint64 `json:"leafIndices"`
}

type inclusionWitness struct {
	LeafIndex uint64   `json:"leafIndex"`
	Leaf      string   `json:"leaf"`
	Siblings  []string `json:"siblings"`
}

type inclusionProofsResponse struct {
	Witnesses []inclusionWitness `json:"witnesses"`
}

type inclusionProofsError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// handlePieceInclusionProofs returns Merkle inclusion proofs for leaves of a public piece.
func (p *PDPService) handlePieceInclusionProofs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")

	piece, err := ParsePieceCidV2(chi.URLParam(r, "pieceCid"))
	if err != nil || !commcidv2.IsPieceCidV2(piece.CidV2) {
		writeInclusionProofsError(w, http.StatusBadRequest, INCLUSION_PROOF_INVALID_REQUEST, "pieceCid must be a piece CID v2")
		return
	}
	commitment, err := commcid.CIDToPieceCommitmentV1(piece.CidV1)
	if err != nil {
		writeInclusionProofsError(w, http.StatusBadRequest, INCLUSION_PROOF_INVALID_REQUEST, "pieceCid must be a piece CID v2")
		return
	}
	var root [proof.NODE_SIZE]byte
	copy(root[:], commitment)

	var req inclusionProofsRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, INCLUSION_PROOF_MAX_BODY))
	if err := dec.Decode(&req); err != nil {
		writeInclusionProofsBodyError(w, err)
		return
	}
	if _, err := dec.Token(); err != io.EOF {
		writeInclusionProofsBodyError(w, err)
		return
	}
	paddedSize := padreader.PaddedSize(piece.RawSize).Padded()
	leaves, err := validateLeafIndices(req.LeafIndices, uint64(paddedSize)/proof.NODE_SIZE)
	if err != nil {
		writeInclusionProofsError(w, http.StatusBadRequest, INCLUSION_PROOF_INVALID_REQUEST, err.Error())
		return
	}

	if p.witnessDenylist != nil {
		denied, ready := p.witnessDenylist.IsDenied(piece.CidV2)
		if !ready {
			writeInclusionProofsError(w, http.StatusServiceUnavailable, INCLUSION_PROOF_DENYLIST_NOT_READY, "denylist is not loaded yet")
			return
		}
		if denied {
			writeInclusionProofsError(w, http.StatusUnavailableForLegalReasons, INCLUSION_PROOF_BLOCKED, "piece is blocked by the denylist")
			return
		}
	}

	select {
	case p.witnessSlots <- struct{}{}:
	default:
		writeInclusionProofsError(w, http.StatusTooManyRequests, INCLUSION_PROOF_TOO_MANY_REQUESTS, "too many concurrent requests")
		return
	}
	proofs, err := func() ([]*proof.RawMerkleProof, error) {
		defer func() { <-p.witnessSlots }()
		return p.inclusionProofs(ctx, piece, paddedSize, root, leaves)
	}()
	switch {
	case err == nil:
	case errors.Is(err, errWitnessNotReady):
		writeInclusionProofsError(w, http.StatusServiceUnavailable, INCLUSION_PROOF_NOT_READY, "inclusion proofs are not ready yet")
		return
	case errors.Is(err, os.ErrNotExist):
		writeInclusionProofsError(w, http.StatusNotFound, INCLUSION_PROOF_NOT_FOUND, "piece not found")
		return
	case ctx.Err() != nil:
		return
	default:
		log.Errorw("generating inclusion proofs", "piece", piece.CidV2, "error", err)
		writeInclusionProofsError(w, http.StatusServiceUnavailable, INCLUSION_PROOF_READ_FAILED, "inclusion proofs could not be generated")
		return
	}

	resp := inclusionProofsResponse{Witnesses: make([]inclusionWitness, len(proofs))}
	for i, pr := range proofs {
		siblings := make([]string, len(pr.Proof))
		for j, sibling := range pr.Proof {
			siblings[j] = "0x" + hex.EncodeToString(sibling[:])
		}
		resp.Witnesses[i] = inclusionWitness{
			LeafIndex: leaves[i],
			Leaf:      "0x" + hex.EncodeToString(pr.Leaf[:]),
			Siblings:  siblings,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func validateLeafIndices(indices []*uint64, leafCount uint64) ([]uint64, error) {
	if len(indices) == 0 {
		return nil, xerrors.New("leafIndices must not be empty")
	}
	if len(indices) > INCLUSION_PROOF_MAX_LEAVES {
		return nil, xerrors.Errorf("leafIndices has %d entries, at most %d are allowed", len(indices), INCLUSION_PROOF_MAX_LEAVES)
	}
	leaves := make([]uint64, len(indices))
	seen := make(map[uint64]struct{}, len(indices))
	for i, index := range indices {
		if index == nil {
			return nil, xerrors.New("leafIndices must not contain null")
		}
		if *index >= leafCount {
			return nil, xerrors.Errorf("leaf index %d is outside the piece", *index)
		}
		if _, ok := seen[*index]; ok {
			return nil, xerrors.Errorf("leaf index %d is repeated", *index)
		}
		seen[*index] = struct{}{}
		leaves[i] = *index
	}
	return leaves, nil
}

// inclusionProofs returns proofs for leaves, each checked against root.
func (p *PDPService) inclusionProofs(ctx context.Context, piece *PieceCidInfo, paddedSize abi.PaddedPieceSize, root [proof.NODE_SIZE]byte, leaves []uint64) ([]*proof.RawMerkleProof, error) {
	indices := make([]int64, len(leaves))
	for i, leaf := range leaves {
		indices[i] = int64(leaf)
	}

	var proofs []*proof.RawMerkleProof
	var err error
	if paddedSize <= proof.MIN_PADDED_PIECE_SIZE_FOR_CACHE {
		proofs, err = p.memtreeWitnesses(ctx, piece, paddedSize, root, indices)
	} else {
		proofs, err = p.snapshotWitnesses(ctx, piece, paddedSize, root, indices)
	}
	if err != nil {
		return nil, err
	}
	for i, pr := range proofs {
		if !proof.VerifyProof(pr.Leaf, pr.Proof, root, leaves[i]) {
			return nil, xerrors.Errorf("witness for leaf %d does not verify", leaves[i])
		}
	}
	return proofs, nil
}

func (p *PDPService) openWitnessPiece(ctx context.Context, piece *PieceCidInfo) (storiface.Reader, error) {
	data, err := p.witnessPieces.ReadPiece(ctx, piece.CidV2, int64(piece.RawSize))
	if err != nil {
		return nil, xerrors.Errorf("opening piece: %w", err)
	}
	if data == nil {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func (p *PDPService) memtreeWitnesses(ctx context.Context, piece *PieceCidInfo, paddedSize abi.PaddedPieceSize, root [proof.NODE_SIZE]byte, leaves []int64) ([]*proof.RawMerkleProof, error) {
	data, err := p.openWitnessPiece(ctx, piece)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = data.Close()
	}()

	unpadded := paddedSize.Unpadded()
	padded := io.MultiReader(io.LimitReader(data, int64(piece.RawSize)), nullreader.NewNullReader(unpadded-abi.UnpaddedPieceSize(piece.RawSize)))
	// The piece file is found by root, so a CID with another raw size opens it too.
	memtree, err := proof.BuildSha254Memtree(padded, unpadded)
	if err != nil {
		err = xerrors.Errorf("building piece tree: %w", err)
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, p.unreferencedOr(ctx, piece, err)
		}
		return nil, err
	}
	defer pool.Put(memtree)
	if !bytes.Equal(memtree[len(memtree)-proof.NODE_SIZE:], root[:]) {
		return nil, p.unreferencedOr(ctx, piece, xerrors.New("piece data does not match its commitment"))
	}

	proofs := make([]*proof.RawMerkleProof, len(leaves))
	for i, leaf := range leaves {
		proofs[i], err = proof.MemtreeProof(memtree, leaf)
		if err != nil {
			return nil, xerrors.Errorf("proving leaf %d: %w", leaf, err)
		}
	}
	return proofs, nil
}

// snapshotWitnesses proves leaves from the cached layer and queues a rebuild if it is unusable.
func (p *PDPService) snapshotWitnesses(ctx context.Context, piece *PieceCidInfo, paddedSize abi.PaddedPieceSize, root [proof.NODE_SIZE]byte, leaves []int64) ([]*proof.RawMerkleProof, error) {
	has, err := p.witnessPieces.HasPiece(ctx, piece.CidV2)
	if err != nil {
		return nil, xerrors.Errorf("finding piece: %w", err)
	}
	if !has {
		return nil, os.ErrNotExist
	}
	if p.witnessCache == nil {
		return nil, errWitnessNotReady
	}

	layerIdx := commp.SnapshotLayerIndex(INCLUSION_PROOF_SECTION_SIZE)
	nodes, err := p.witnessCache.GetPDPLayer(ctx, piece.CidV2, layerIdx)
	if err != nil {
		return nil, xerrors.Errorf("reading cached layer: %w", err)
	}
	layer, ok := witnessLayerBytes(nodes, layerIdx, paddedSize)
	if !ok {
		return nil, p.requestWitnessCache(ctx, piece)
	}

	data, err := p.openWitnessPiece(ctx, piece)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = data.Close()
	}()
	proofs, err := proof.SnapshotProofs(ctx, data, piece.RawSize, root, layerIdx, layer, leaves, INCLUSION_PROOF_SECTION_READS)
	if errors.Is(err, proof.ErrSnapshotRoot) {
		return nil, p.requestWitnessCache(ctx, piece)
	}
	return proofs, err
}

// witnessLayerBytes concatenates nodes if they are the piece's complete layer.
func witnessLayerBytes(nodes []indexstore.NodeDigest, layerIdx int, paddedSize abi.PaddedPieceSize) ([]byte, bool) {
	if len(nodes) == 0 || uint64(len(nodes)) != uint64(paddedSize)/INCLUSION_PROOF_SECTION_SIZE {
		return nil, false
	}
	layer := make([]byte, len(nodes)*proof.NODE_SIZE)
	for i, node := range nodes {
		if node.Layer != layerIdx || node.Index != int64(i) {
			return nil, false
		}
		copy(layer[i*proof.NODE_SIZE:], node.Hash[:])
	}
	return layer, true
}

const witnessPieceRefs = `pr.piece_cid = ANY($1) AND EXISTS (
	SELECT 1 FROM parked_piece_refs pprf
	JOIN parked_pieces pp ON pp.id = pprf.piece_id
	WHERE pprf.ref_id = pr.piece_ref AND pp.piece_raw_size = $2)`

// requestWitnessCache queues a cache rebuild and always returns an error.
func (p *PDPService) requestWitnessCache(ctx context.Context, piece *PieceCidInfo) error {
	cids := []string{piece.CidV1.String(), piece.CidV2.String()}
	marked, err := p.db.Exec(ctx, `
		UPDATE pdp_piecerefs pr SET needs_save_cache = TRUE
		WHERE pr.needs_save_cache = FALSE AND pr.save_cache_task_id IS NULL AND `+witnessPieceRefs, cids, piece.RawSize)
	if err != nil {
		return xerrors.Errorf("requesting witness cache rebuild: %w", err)
	}
	if marked > 0 {
		return errWitnessNotReady
	}
	return p.unreferencedOr(ctx, piece, errWitnessNotReady)
}

// unreferencedOr returns cause, or os.ErrNotExist if no PDP reference matches the piece.
func (p *PDPService) unreferencedOr(ctx context.Context, piece *PieceCidInfo, cause error) error {
	var referenced bool
	err := p.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pdp_piecerefs pr WHERE `+witnessPieceRefs+`)`,
		[]string{piece.CidV1.String(), piece.CidV2.String()}, piece.RawSize).Scan(&referenced)
	if err != nil {
		return xerrors.Errorf("finding PDP references of piece: %w", err)
	}
	if !referenced {
		return os.ErrNotExist
	}
	return cause
}

func writeInclusionProofsBodyError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeInclusionProofsError(w, http.StatusRequestEntityTooLarge, INCLUSION_PROOF_INVALID_REQUEST, "request body is too large")
		return
	}
	writeInclusionProofsError(w, http.StatusBadRequest, INCLUSION_PROOF_INVALID_REQUEST, "invalid request body")
}

func writeInclusionProofsError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(inclusionProofsError{Code: code, Message: message})
}
