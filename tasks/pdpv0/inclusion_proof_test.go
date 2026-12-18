package pdpv0

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand"
	"net/http"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/golang-jwt/jwt/v4"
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

const witnessTestAudience = "https://sp.example.com"

type witnessMSP struct {
	id     int64
	issuer string
	key    ed25519.PrivateKey
}

func newWitnessMSP(t *testing.T, h *uploadProveHarness, issuer string, restricted bool) witnessMSP {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	m := witnessMSP{issuer: issuer, key: key}
	err = h.db.QueryRow(h.ctx, `
		INSERT INTO pdp_msps (issuer, witness_read, witness_restricted_pieces)
		VALUES ($1, TRUE, $2) RETURNING id`, issuer, restricted).Scan(&m.id)
	require.NoError(t, err)
	_, err = h.db.Exec(h.ctx, `
		INSERT INTO pdp_msp_keys (msp_id, key_id, alg, public_key)
		VALUES ($1, 'test-key', $2, $3)`, m.id, pdp.MSP_ALG_EDDSA, []byte(pub))
	require.NoError(t, err)
	return m
}

func (m witnessMSP) token(t *testing.T, piece cid.Cid) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss":      m.issuer,
		"aud":      witnessTestAudience,
		"exp":      time.Now().Add(pdp.MSP_WITNESS_READ_MAX_TTL).Unix(),
		"op":       pdp.MSP_OP_WITNESS_READ,
		"pieceCid": piece.String(),
	})
	token.Header["kid"] = "test-key"
	signed, err := token.SignedString(m.key)
	require.NoError(t, err)
	return signed
}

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

func requestWitnesses(t *testing.T, h *uploadProveHarness, piece cid.Cid, leaves []uint64, token string) (int, []testWitness, string) {
	t.Helper()
	body, err := json.Marshal(map[string][]uint64{"leafIndices": leaves})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.srv.URL+"/pdp/piece/"+piece.String()+"/inclusion-proofs", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	text := uploadProveHTTPBody(t, res)
	var decoded struct {
		Witnesses []testWitness `json:"witnesses"`
		Code      string        `json:"code"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &decoded), text)
	return res.StatusCode, decoded.Witnesses, decoded.Code
}

func requireWitnesses(t *testing.T, h *uploadProveHarness, v1, v2 cid.Cid, leaves []uint64, token string) []testWitness {
	t.Helper()
	status, witnesses, code := requestWitnesses(t, h, v2, leaves, token)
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

func claimSaveCache(t *testing.T, h *uploadProveHarness, v1 cid.Cid) harmonytask.TaskID {
	t.Helper()
	const taskID = harmonytask.TaskID(9001)
	n, err := h.db.Exec(h.ctx, `
		UPDATE pdp_piecerefs SET save_cache_task_id = $1
		WHERE piece_cid = $2 AND needs_save_cache = TRUE AND save_cache_task_id IS NULL`, taskID, v1.String())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	return taskID
}

func runSaveCache(t *testing.T, h *uploadProveHarness, taskID harmonytask.TaskID) {
	t.Helper()
	done, err := NewTaskPDPSaveCache(h.db, h.cpr, h.cache).Do(h.ctx, taskID, func() bool { return true })
	require.NoError(t, err)
	require.True(t, done)
}

func TestInclusionProofsSmallPieces(t *testing.T) {
	h := newUploadProveHarness(t)
	public := newWitnessMSP(t, h, "https://public.example.com", false)

	t.Run("public piece", func(t *testing.T) {
		raw := bytes.Repeat([]byte{0xab}, 1024)
		v1, v2 := uploadWitnessPiece(t, h, raw, "")
		lastLeaf := uint64(padreader.PaddedSize(uint64(len(raw))).Padded())/proof.NODE_SIZE - 1
		status, _, _ := requestWitnesses(t, h, v2, []uint64{0}, "")
		require.Equal(t, http.StatusUnauthorized, status)
		requireWitnesses(t, h, v1, v2, []uint64{5, 0, lastLeaf}, public.token(t, v2))
	})

	t.Run("CID with another raw size", func(t *testing.T) {
		raw := bytes.Repeat([]byte{0xcd}, 1024)
		v1, v2 := uploadWitnessPiece(t, h, raw, "")
		for _, size := range []uint64{1023, 1025} {
			other, err := commcid.PieceCidV2FromV1(v1, size)
			require.NoError(t, err)
			status, _, _ := requestWitnesses(t, h, v2, []uint64{0}, public.token(t, other))
			require.Equal(t, http.StatusUnauthorized, status, "token bound to a different raw size")
			status, _, code := requestWitnesses(t, h, other, []uint64{0}, public.token(t, other))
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
			status, _, code := requestWitnesses(t, h, v2, []uint64{0}, public.token(t, v2))
			require.Equal(t, http.StatusServiceUnavailable, status, name)
			require.Equal(t, pdp.INCLUSION_PROOF_READ_FAILED, code, name)
		}
	})

	t.Run("restricted piece", func(t *testing.T) {
		v1, v2 := uploadWitnessPiece(t, h, feeCAR(t), pdp.DATASET_READ_RESTRICTED)
		status, _, code := requestWitnesses(t, h, v2, []uint64{0}, public.token(t, v2))
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)

		restricted := newWitnessMSP(t, h, "https://restricted.example.com", true)
		token := restricted.token(t, v2)
		requireWitnesses(t, h, v1, v2, []uint64{0}, token)

		req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.srv.URL+"/piece/"+v2.String(), nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, res.StatusCode, uploadProveHTTPBody(t, res))
	})

	t.Run("unknown piece", func(t *testing.T) {
		_, v2 := witnessPieceCIDs(t, bytes.Repeat([]byte{0x17}, 2000))
		status, _, code := requestWitnesses(t, h, v2, []uint64{0}, public.token(t, v2))
		require.Equal(t, http.StatusNotFound, status)
		require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)
	})
}

// TestInclusionProofsLargePiece follows one piece above the cache threshold from staging,
// through a data set add and a lost or damaged cache, to being held only by acl-pieces.
func TestInclusionProofsLargePiece(t *testing.T) {
	h := newUploadProveHarness(t)
	ctx := t.Context()
	msp := newWitnessMSP(t, h, "https://msp.example.com", false)

	raw := make([]byte, 34<<20+12345)
	_, err := rand.New(rand.NewSource(7)).Read(raw)
	require.NoError(t, err)
	v1, v2 := uploadWitnessPiece(t, h, raw, "")
	token := msp.token(t, v2)

	paddedSize := padreader.PaddedSize(uint64(len(raw))).Padded()
	sectionLeaves := uint64(PaddedReadSize) / proof.NODE_SIZE
	leaves := []uint64{
		5*sectionLeaves + 77, 0, 5*sectionLeaves + 3,
		uint64(len(raw))*128/127/proof.NODE_SIZE - 1,
		uint64(paddedSize)/proof.NODE_SIZE - 1,
	}
	requireNotReady := func(msg string) {
		t.Helper()
		status, _, code := requestWitnesses(t, h, v2, leaves, token)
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
	status, _, code := requestWitnesses(t, h, sameRoot, []uint64{0}, msp.token(t, sameRoot))
	require.Equal(t, http.StatusNotFound, status, "a CID that no PDP reference matches")
	require.Equal(t, pdp.INCLUSION_PROOF_NOT_FOUND, code)

	requireNotReady("before the cache is built")
	taskID := claimSaveCache(t, h, v1)
	task := NewTaskPDPSaveCache(h.db, interruptedProofReader{inner: h.cpr}, h.cache)
	_, err = task.Do(ctx, taskID, func() bool { return true })
	require.ErrorContains(t, err, "read interrupted")
	h.stop()
	h = startUploadProveHarness(t, h.db, h.root)
	requireNotReady("after an interrupted cache build")
	runSaveCache(t, h, taskID)
	staged := requireWitnesses(t, h, v1, v2, leaves, token)

	recordKeeper := common.HexToAddress("0x2222222222222222222222222222222222222222")
	createBody, err := json.Marshal(map[string]string{"recordKeeper": recordKeeper.Hex()})
	require.NoError(t, err)
	createRes, err := http.Post(h.srv.URL+"/pdp/data-sets", "application/json", bytes.NewReader(createBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, createRes.StatusCode, uploadProveHTTPBody(t, createRes))
	createTxHash := path.Base(createRes.Header.Get("Location"))
	const dataSetID int64 = 4242
	_, err = h.db.Exec(ctx, `
		INSERT INTO pdp_data_sets (id, create_message_hash, service, proving_period, challenge_window, init_ready, ipfs_indexing, acl)
		VALUES ($1, $2, 'public', 100, 10, FALSE, FALSE, 0)`, dataSetID, createTxHash)
	require.NoError(t, err)
	dataSet := sql.NullInt64{Int64: dataSetID, Valid: true}
	require.NoError(t, materializeLandedReceipt(ctx, h.db, OutstandingReceipt{
		TxHash: createTxHash, DataSet: dataSet, HasCreate: true,
	}, nil))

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
	addTxHash := path.Base(addRes.Header.Get("Location"))
	require.Equal(t, staged, requireWitnesses(t, h, v1, v2, leaves, token), "while the add is unconfirmed")

	require.NoError(t, materializeLandedReceipt(ctx, h.db, OutstandingReceipt{
		TxHash: addTxHash, DataSet: dataSet, HasAddPiece: true,
	}, map[uint64]int64{0: 7}))
	var confirmed bool
	require.NoError(t, h.db.QueryRow(ctx, `
		SELECT a.pieces_added AND a.add_message_ok AND w.tx_status = 'confirmed' AND w.tx_success
		FROM pdp_data_set_piece_adds a
		JOIN message_waits_eth w ON w.signed_tx_hash = a.add_message_hash
		JOIN pdp_data_set_pieces p ON p.add_message_hash = a.add_message_hash AND p.pdp_pieceref = a.pdp_pieceref
		WHERE a.add_message_hash = $1`, addTxHash).Scan(&confirmed))
	require.True(t, confirmed)
	require.Equal(t, staged, requireWitnesses(t, h, v1, v2, leaves, token), "after the add is confirmed")

	requireRebuild := func(name string) {
		t.Helper()
		require.False(t, needsSaveCache(), name)
		requireNotReady("with a " + name + " cache")
		require.True(t, needsSaveCache(), name)
		runSaveCache(t, h, claimSaveCache(t, h, v1))
		require.Equal(t, staged, requireWitnesses(t, h, v1, v2, leaves, token), "after rebuilding a "+name+" cache")
	}
	for _, damage := range []struct {
		name  string
		apply func()
	}{
		{"lost", func() { h.cache.nodes = nil }},
		{"truncated", func() { h.cache.nodes = h.cache.nodes[:len(h.cache.nodes)/2] }},
		{"corrupted", func() { h.cache.nodes[3].Hash[0] ^= 1 }},
	} {
		damage.apply()
		requireRebuild(damage.name)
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

	requireDenied := func(want int) {
		t.Helper()
		reads := h.cache.layerReads
		status, _, _ := requestWitnesses(t, h, v2, leaves, token)
		require.Equal(t, want, status)
		require.Equal(t, reads, h.cache.layerReads)
		require.False(t, needsSaveCache())
	}
	setRestricted := func(allowed bool) {
		t.Helper()
		_, err := h.db.Exec(ctx, `UPDATE pdp_msps SET witness_restricted_pieces = $1 WHERE id = $2`, allowed, msp.id)
		require.NoError(t, err)
	}
	requireDenied(http.StatusNotFound)
	setRestricted(true)
	require.Equal(t, staged, requireWitnesses(t, h, v1, v2, leaves, token))
	setRestricted(false)
	requireDenied(http.StatusNotFound)
	h.cache.nodes = nil
	requireDenied(http.StatusNotFound)
	setRestricted(true)
	requireRebuild("missing restricted")
	h.cache.nodes[3].Hash[0] ^= 1
	requireRebuild("corrupt restricted")

	_, err = h.db.Exec(ctx, `UPDATE pdp_msps SET witness_read = FALSE WHERE id = $1`, msp.id)
	require.NoError(t, err)
	requireDenied(http.StatusForbidden)
	_, err = h.db.Exec(ctx, `UPDATE pdp_msps SET witness_read = TRUE, enabled = FALSE WHERE id = $1`, msp.id)
	require.NoError(t, err)
	requireDenied(http.StatusUnauthorized)
	_, err = h.db.Exec(ctx, `UPDATE pdp_msps SET enabled = TRUE WHERE id = $1`, msp.id)
	require.NoError(t, err)
	require.Equal(t, staged, requireWitnesses(t, h, v1, v2, leaves, token))
	_, err = h.db.Exec(ctx, `UPDATE pdp_msp_keys SET revoked_at = NOW() WHERE msp_id = $1`, msp.id)
	require.NoError(t, err)
	requireDenied(http.StatusUnauthorized)
}
