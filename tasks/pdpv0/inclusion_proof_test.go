package pdpv0

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	commcid "github.com/filecoin-project/go-fil-commcid"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/filecoin-project/go-padreader"

	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/lib/proof"
	"github.com/filecoin-project/curio/lib/storiface"
	"github.com/filecoin-project/curio/pdp"
)

type testWitness struct {
	LeafIndex uint64   `json:"leafIndex"`
	Leaf      string   `json:"leaf"`
	Siblings  []string `json:"siblings"`
}

func witnessPieceCIDs(t *testing.T, raw []byte) (v1, v2 cid.Cid) {
	t.Helper()
	cp := &commp.Calc{}
	_, err := cp.Write(raw)
	require.NoError(t, err)
	digest, _, err := cp.Digest()
	require.NoError(t, err)
	v1, err = commcid.DataCommitmentV1ToCID(digest)
	require.NoError(t, err)
	v2, err = commcid.DataCommitmentToPieceCidv2(digest, uint64(len(raw)))
	require.NoError(t, err)
	return v1, v2
}

func uploadWitnessPiece(t *testing.T, h *uploadProveHarness, raw []byte, read string) (v1, v2 cid.Cid) {
	t.Helper()
	v1, v2 = witnessPieceCIDs(t, raw)
	post := map[string]string{"pieceCid": v2.String()}
	if read != "" {
		post["read"] = read
	}
	postBody, err := json.Marshal(post)
	require.NoError(t, err)
	postRes, err := http.Post(h.srv.URL+"/pdp/piece", "application/json", bytes.NewReader(postBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, postRes.StatusCode, uploadProveHTTPBody(t, postRes))
	uploadLoc := postRes.Header.Get("Location")

	putReq, err := http.NewRequest(http.MethodPut, h.srv.URL+uploadLoc, bytes.NewReader(raw))
	require.NoError(t, err)
	putRes, err := http.DefaultClient.Do(putReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, putRes.StatusCode, uploadProveHTTPBody(t, putRes))
	return v1, v2
}

func requestWitnesses(t *testing.T, h *uploadProveHarness, piece cid.Cid, leaves []uint64) (int, []testWitness, string) {
	t.Helper()
	body, err := json.Marshal(map[string][]uint64{"leafIndices": leaves})
	require.NoError(t, err)
	res, err := http.Post(h.srv.URL+"/pdp/piece/"+piece.String()+"/inclusion-proofs", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	text := uploadProveHTTPBody(t, res)
	var decoded struct {
		Witnesses []testWitness `json:"witnesses"`
		Code      string        `json:"code"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &decoded), text)
	return res.StatusCode, decoded.Witnesses, decoded.Code
}

func requireWitnesses(t *testing.T, h *uploadProveHarness, v1, v2 cid.Cid, leaves []uint64) []testWitness {
	t.Helper()
	status, witnesses, code := requestWitnesses(t, h, v2, leaves)
	require.Equal(t, http.StatusOK, status, code)
	require.Len(t, witnesses, len(leaves))

	commitment, err := commcid.CIDToPieceCommitmentV1(v1)
	require.NoError(t, err)
	node := func(s string) [proof.NODE_SIZE]byte {
		require.True(t, strings.HasPrefix(s, "0x"), s)
		b, err := hex.DecodeString(s[2:])
		require.NoError(t, err)
		require.Len(t, b, proof.NODE_SIZE)
		return [proof.NODE_SIZE]byte(b)
	}
	for i, w := range witnesses {
		require.Equal(t, leaves[i], w.LeafIndex)
		siblings := make([][proof.NODE_SIZE]byte, len(w.Siblings))
		for j, s := range w.Siblings {
			siblings[j] = node(s)
		}
		require.True(t, proof.VerifyProof(node(w.Leaf), siblings, [proof.NODE_SIZE]byte(commitment), leaves[i]), "leaf %d", leaves[i])
	}
	return witnesses
}

type interruptedProofReader struct {
	inner PieceReader
}

func (r interruptedProofReader) ReadForProof(ctx context.Context, pc cid.Cid) (storiface.Reader, uint64, error) {
	reader, size, err := r.inner.ReadForProof(ctx, pc)
	if err != nil {
		return nil, 0, err
	}
	return &interruptedReader{Reader: reader, left: int64(size / 2)}, size, nil
}

type interruptedReader struct {
	storiface.Reader
	left int64
}

func (r *interruptedReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, errors.New("read interrupted")
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.Reader.Read(p)
	r.left -= int64(n)
	return n, err
}

func runSaveCache(t *testing.T, h *uploadProveHarness, v1 cid.Cid, reader PieceReader) error {
	t.Helper()
	const taskID = harmonytask.TaskID(9001)
	n, err := h.db.Exec(h.ctx, `UPDATE pdp_piecerefs SET save_cache_task_id = $1 WHERE piece_cid = $2 AND needs_save_cache = TRUE`, taskID, v1.String())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	_, err = NewTaskPDPSaveCache(h.db, reader, h.cache).Do(h.ctx, taskID, func() bool { return true })
	return err
}

func TestInclusionProofsSmallPieces(t *testing.T) {
	h := newUploadProveHarness(t)

	t.Run("public piece", func(t *testing.T) {
		raw := bytes.Repeat([]byte{0xab}, 1024)
		v1, v2 := uploadWitnessPiece(t, h, raw, "")
		lastLeaf := uint64(padreader.PaddedSize(uint64(len(raw))).Padded())/proof.NODE_SIZE - 1
		requireWitnesses(t, h, v1, v2, []uint64{5, 0, lastLeaf})
	})

	t.Run("CID with another raw size", func(t *testing.T) {
		raw := bytes.Repeat([]byte{0xcd}, 1024)
		v1, _ := uploadWitnessPiece(t, h, raw, "")
		for _, size := range []uint64{1023, 1025} {
			other, err := commcid.PieceCidV2FromV1(v1, size)
			require.NoError(t, err)
			status, _, code := requestWitnesses(t, h, other, []uint64{0})
			require.Equal(t, http.StatusNotFound, status, "raw size %d", size)
			require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)
		}
	})

	t.Run("damaged piece", func(t *testing.T) {
		raw := bytes.Repeat([]byte{0xee}, 1024)
		_, v2 := uploadWitnessPiece(t, h, raw, "")
		locations, err := h.hs.Public.Locations(h.ctx, v2.String())
		require.NoError(t, err)
		require.NotEmpty(t, locations)
		flipped := bytes.Clone(raw)
		flipped[100] ^= 1
		for name, data := range map[string][]byte{"flipped byte": flipped, "truncated": raw[:1000]} {
			require.NoError(t, h.hs.Public.DeleteCID(h.ctx, v2.String()))
			_, err = h.hs.Public.WriteLocal(locations[0].StorageID, v2, bytes.NewReader(data))
			require.NoError(t, err)
			status, _, code := requestWitnesses(t, h, v2, []uint64{0})
			require.Equal(t, http.StatusServiceUnavailable, status, name)
			require.Equal(t, pdp.INCLUSION_PROOF_READ_FAILED, code, name)
		}
	})

	t.Run("restricted piece", func(t *testing.T) {
		_, v2 := uploadWitnessPiece(t, h, feeCAR(t), pdp.DATASET_READ_RESTRICTED)
		status, _, code := requestWitnesses(t, h, v2, []uint64{0})
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)
	})

	t.Run("unknown piece", func(t *testing.T) {
		_, v2 := witnessPieceCIDs(t, bytes.Repeat([]byte{0x17}, 2000))
		status, _, code := requestWitnesses(t, h, v2, []uint64{0})
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)
	})
}

// TestInclusionProofsLargePiece follows one piece above the cache threshold from staging,
// through a data set add and a lost or damaged cache, to being held only by acl-pieces.
func TestInclusionProofsLargePiece(t *testing.T) {
	h := newUploadProveHarness(t)
	ctx := h.ctx

	raw := make([]byte, 34<<20+12345)
	_, err := rand.New(rand.NewSource(7)).Read(raw)
	require.NoError(t, err)
	v1, v2 := uploadWitnessPiece(t, h, raw, "")

	paddedSize := padreader.PaddedSize(uint64(len(raw))).Padded()
	sectionLeaves := uint64(PaddedReadSize) / proof.NODE_SIZE
	leaves := []uint64{
		5*sectionLeaves + 77, 0, 5*sectionLeaves + 3,
		uint64(len(raw))*128/127/proof.NODE_SIZE - 1,
		uint64(paddedSize)/proof.NODE_SIZE - 1,
	}
	requireNotReady := func(msg string) {
		t.Helper()
		status, _, code := requestWitnesses(t, h, v2, leaves)
		require.Equal(t, http.StatusServiceUnavailable, status, msg)
		require.Equal(t, pdp.INCLUSION_PROOF_NOT_READY, code, msg)
	}
	needsSaveCache := func() bool {
		t.Helper()
		var needs bool
		require.NoError(t, h.db.QueryRow(ctx, `SELECT needs_save_cache FROM pdp_piecerefs WHERE piece_cid = $1`, v1.String()).Scan(&needs))
		return needs
	}

	sameRoot, err := commcid.PieceCidV2FromV1(v1, uint64(len(raw))+1)
	require.NoError(t, err)
	status, _, code := requestWitnesses(t, h, sameRoot, []uint64{0})
	require.Equal(t, http.StatusNotFound, status, "a CID that no PDP reference matches")
	require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)

	requireNotReady("before the cache is built")
	require.Error(t, runSaveCache(t, h, v1, interruptedProofReader{inner: h.cpr}))
	requireNotReady("after an interrupted cache build")
	require.NoError(t, runSaveCache(t, h, v1, h.cpr))
	staged := requireWitnesses(t, h, v1, v2, leaves)

	recordKeeper := common.HexToAddress("0x2222222222222222222222222222222222222222")
	createBody, err := json.Marshal(map[string]string{"recordKeeper": recordKeeper.Hex()})
	require.NoError(t, err)
	createRes, err := http.Post(h.srv.URL+"/pdp/data-sets", "application/json", bytes.NewReader(createBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createRes.StatusCode, uploadProveHTTPBody(t, createRes))
	createTxHash := strings.TrimPrefix(createRes.Header.Get("Location"), "/pdp/data-sets/created/")
	const dataSetID int64 = 4242
	_, err = h.db.Exec(ctx, `
		INSERT INTO pdp_data_sets (id, create_message_hash, service, proving_period, challenge_window, init_ready, ipfs_indexing, acl)
		VALUES ($1, $2, 'public', 100, 10, FALSE, FALSE, 0)`, dataSetID, createTxHash)
	require.NoError(t, err)

	addBody, err := json.Marshal(map[string]any{
		"pieces": []map[string]any{{
			"pieceCid":  v2.String(),
			"subPieces": []map[string]string{{"subPieceCid": v2.String()}},
		}},
	})
	require.NoError(t, err)
	addRes, err := http.Post(h.srv.URL+"/pdp/data-sets/"+strconv.FormatInt(dataSetID, 10)+"/pieces", "application/json", bytes.NewReader(addBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, addRes.StatusCode, uploadProveHTTPBody(t, addRes))
	addLoc := addRes.Header.Get("Location")
	require.Equal(t, staged, requireWitnesses(t, h, v1, v2, leaves), "while the add is unconfirmed")

	var pieceRefID int64
	require.NoError(t, h.db.QueryRow(ctx, `SELECT id FROM pdp_piecerefs WHERE piece_cid = $1`, v1.String()).Scan(&pieceRefID))
	_, err = h.db.Exec(ctx, `
		INSERT INTO pdp_data_set_pieces (
			data_set, piece, add_message_hash, add_message_index, piece_id,
			sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref
		) VALUES ($1, $2, $3, 0, 7, $4, 0, $5, $6)`,
		dataSetID, v1.String(), addLoc[strings.LastIndex(addLoc, "/")+1:], v1.String(), int64(paddedSize), pieceRefID)
	require.NoError(t, err)
	require.Equal(t, staged, requireWitnesses(t, h, v1, v2, leaves), "after the add is confirmed")

	for _, damage := range []struct {
		name  string
		apply func()
	}{
		{"lost", func() { h.cache.nodes = nil }},
		{"truncated", func() { h.cache.nodes = h.cache.nodes[:len(h.cache.nodes)/2] }},
		{"corrupted", func() { h.cache.nodes[3].Hash[0] ^= 1 }},
	} {
		require.False(t, needsSaveCache(), damage.name)
		damage.apply()
		requireNotReady("with a " + damage.name + " cache")
		require.True(t, needsSaveCache(), damage.name)
		require.NoError(t, runSaveCache(t, h, v1, h.cpr))
		require.Equal(t, staged, requireWitnesses(t, h, v1, v2, leaves), "after rebuilding a "+damage.name+" cache")
	}

	locations, err := h.hs.Public.Locations(ctx, v2.String())
	require.NoError(t, err)
	require.NotEmpty(t, locations)
	_, err = h.hs.ACL.WriteLocal(locations[0].StorageID, v2, bytes.NewReader(raw))
	require.NoError(t, err)
	require.NoError(t, h.hs.Public.DeleteCID(ctx, v2.String()))
	inOpen, err := h.hs.Public.HasFile(ctx, v2)
	require.NoError(t, err)
	require.False(t, inOpen)
	inACL, err := h.hs.ACL.HasFile(ctx, v2)
	require.NoError(t, err)
	require.True(t, inACL)
	require.NotEmpty(t, h.cache.nodes)

	status, _, code = requestWitnesses(t, h, v2, leaves)
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)

	h.cache.nodes = nil
	status, _, code = requestWitnesses(t, h, v2, leaves)
	require.Equal(t, http.StatusNotFound, status, "without a cache")
	require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)
	require.False(t, needsSaveCache(), "a piece outside open-pieces is not queued for a rebuild")
}
