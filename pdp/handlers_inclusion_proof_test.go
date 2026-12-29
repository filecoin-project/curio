package pdp

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/go-commp-utils/zerocomm"
	commcid "github.com/filecoin-project/go-fil-commcid"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/filecoin-project/curio/lib/proof"
	"github.com/filecoin-project/curio/lib/storiface"
	"github.com/filecoin-project/curio/market/indexstore"
)

// Raw bytes 0 through 126, the example piece of filecoin-project/rhizome#1.
const inclusionProofExamplePiece = "bafkzcibcaablqfyjsvd3rrmqmd7n4f7i73ybzuxfq4p4za6lft2jeaaaaguxefq"

const witnessTestPadded = abi.PaddedPieceSize(64 << 20)

type witnessTestPieces struct {
	open func() storiface.Reader
}

func (p witnessTestPieces) HasPiece(context.Context, cid.Cid) (bool, error) {
	return p.open() != nil, nil
}

func (p witnessTestPieces) ReadPiece(context.Context, cid.Cid, int64) (storiface.Reader, error) {
	return p.open(), nil
}

type witnessTestBytes struct {
	*bytes.Reader
}

func (witnessTestBytes) Close() error { return nil }

type witnessTestZeros struct {
	flipAt int64
	err    error
	off    int64
}

func (z *witnessTestZeros) ReadAt(b []byte, off int64) (int, error) {
	if z.err != nil {
		return 0, z.err
	}
	clear(b)
	if i := z.flipAt - off; i >= 0 && i < int64(len(b)) {
		b[i] = 1
	}
	return len(b), nil
}

func (z *witnessTestZeros) Read(b []byte) (int, error) {
	n, err := z.ReadAt(b, z.off)
	z.off += int64(n)
	return n, err
}

func (*witnessTestZeros) Seek(int64, int) (int64, error) { return 0, errors.New("not seekable") }
func (*witnessTestZeros) Close() error                   { return nil }

func zeroPieces() witnessTestPieces {
	return witnessTestPieces{open: func() storiface.Reader { return &witnessTestZeros{flipAt: -1} }}
}

func examplePieces() witnessTestPieces {
	raw := make([]byte, 127)
	for i := range raw {
		raw[i] = byte(i)
	}
	return witnessTestPieces{open: func() storiface.Reader { return witnessTestBytes{bytes.NewReader(raw)} }}
}

type witnessTestCache struct {
	nodes  []indexstore.NodeDigest
	err    error
	onRead func()
}

func (c witnessTestCache) GetPDPLayer(context.Context, cid.Cid, int) ([]indexstore.NodeDigest, error) {
	if c.onRead != nil {
		c.onRead()
	}
	return c.nodes, c.err
}

type witnessTestDenylist struct {
	denied, ready bool
}

func (d witnessTestDenylist) IsDenied(cid.Cid) (bool, bool) { return d.denied, d.ready }

func zeroWitnessPiece(t *testing.T) (cid.Cid, [proof.NODE_SIZE]byte, []indexstore.NodeDigest) {
	t.Helper()
	v1 := zerocomm.ZeroPieceCommitment(witnessTestPadded.Unpadded())
	pcid, err := commcid.PieceCidV2FromV1(v1, uint64(witnessTestPadded.Unpadded()))
	require.NoError(t, err)
	commitment, err := commcid.CIDToPieceCommitmentV1(v1)
	require.NoError(t, err)
	sectionRoot, err := commcid.CIDToPieceCommitmentV1(zerocomm.ZeroPieceCommitment(abi.PaddedPieceSize(INCLUSION_PROOF_SECTION_SIZE).Unpadded()))
	require.NoError(t, err)

	nodes := make([]indexstore.NodeDigest, witnessTestPadded/INCLUSION_PROOF_SECTION_SIZE)
	for i := range nodes {
		nodes[i] = indexstore.NodeDigest{
			Layer: commp.SnapshotLayerIndex(INCLUSION_PROOF_SECTION_SIZE),
			Index: int64(i),
			Hash:  [proof.NODE_SIZE]byte(sectionRoot),
		}
	}
	return pcid, [proof.NODE_SIZE]byte(commitment), nodes
}

func newWitnessTestService(pieces WitnessPieceReader, cache WitnessCache) *PDPService {
	return &PDPService{
		witnessPieces: pieces,
		witnessCache:  cache,
		witnessSlots:  make(chan struct{}, 1),
		verifyWitness: func(r *http.Request, _ string) (MSPGrant, error) {
			return MSPGrant{RestrictedPieces: r.Header.Get("Authorization") == "Bearer restricted"}, nil
		},
	}
}

func postInclusionProofs(p *PDPService, pieceCid, body string) *httptest.ResponseRecorder {
	return postInclusionProofsAs(p, pieceCid, body, "public")
}

func postInclusionProofsAs(p *PDPService, pieceCid, body, token string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Post("/pdp/piece/{pieceCid}/inclusion-proofs", p.handlePieceInclusionProofs)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/pdp/piece/"+pieceCid+"/inclusion-proofs", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	r.ServeHTTP(rec, req)
	return rec
}

func requireInclusionProofsError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var body inclusionProofsError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, code, body.Code)
}

func witnessTestNode(t *testing.T, s string) [proof.NODE_SIZE]byte {
	t.Helper()
	require.Len(t, s, 2+2*proof.NODE_SIZE)
	require.Equal(t, "0x", s[:2])
	require.Equal(t, strings.ToLower(s), s)
	b, err := hex.DecodeString(s[2:])
	require.NoError(t, err)
	return [proof.NODE_SIZE]byte(b)
}

func TestInclusionProofsAuthorizationErrors(t *testing.T) {
	pcid, _, nodes := zeroWitnessPiece(t)
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{ErrMSPUnauthenticated, http.StatusUnauthorized, INCLUSION_PROOF_UNAUTHENTICATED},
		{ErrMSPForbidden, http.StatusForbidden, INCLUSION_PROOF_FORBIDDEN},
		{errors.New("database unavailable"), http.StatusServiceUnavailable, INCLUSION_PROOF_AUTH_UNAVAILABLE},
	} {
		t.Run(tc.code, func(t *testing.T) {
			pieces := witnessTestPieces{open: func() storiface.Reader {
				t.Fatal("unexpected piece access")
				return nil
			}}
			p := newWitnessTestService(pieces, witnessTestCache{nodes: nodes, onRead: func() { t.Fatal("unexpected cache access") }})
			p.witnessACLPieces = pieces
			p.witnessDenylist = witnessTestDenylist{ready: true, denied: true}
			p.verifyWitness = func(_ *http.Request, pieceCID string) (MSPGrant, error) {
				require.Equal(t, pcid.String(), pieceCID)
				return MSPGrant{}, fmt.Errorf("private detail: %w", tc.err)
			}

			rec := postInclusionProofs(p, strings.ToUpper(pcid.String()), `{"leafIndices":[1]}`)
			requireInclusionProofsError(t, rec, tc.status, tc.code)
			require.NotContains(t, rec.Body.String(), "private detail")
			if tc.status == http.StatusUnauthorized {
				require.Equal(t, "Bearer", rec.Header().Get("WWW-Authenticate"))
			}
		})
	}
}

func TestInclusionProofsConcurrentGrants(t *testing.T) {
	p := newWitnessTestService(witnessTestPieces{open: func() storiface.Reader { return nil }}, nil)
	p.witnessSlots = make(chan struct{}, 2)

	// Keep the authorized request inside the ACL reader while the public-only request runs.
	opened, resume := make(chan struct{}), make(chan struct{})
	var opens atomic.Int32
	p.witnessACLPieces = witnessTestPieces{open: func() storiface.Reader {
		if opens.Add(1) == 1 {
			close(opened)
			<-resume
		}
		return examplePieces().open()
	}}
	const body = `{"leafIndices":[1]}`
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- postInclusionProofsAs(p, inclusionProofExamplePiece, body, "restricted")
	}()
	select {
	case <-opened:
	case rec := <-done:
		t.Fatalf("expected ACL read, got %d: %s", rec.Code, rec.Body.String())
	}
	denied := postInclusionProofs(p, inclusionProofExamplePiece, body)
	close(resume)
	allowed := <-done
	require.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())
	requireInclusionProofsError(t, denied, http.StatusNotFound, INCLUSION_PROOF_NOT_FOUND)
	require.Equal(t, int32(1), opens.Load())
}

func TestInclusionProofsIssueExample(t *testing.T) {
	p := newWitnessTestService(examplePieces(), nil)

	rec := postInclusionProofs(p, inclusionProofExamplePiece, `{"leafIndices":[1]}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.JSONEq(t, `{"witnesses":[{
		"leafIndex":1,
		"leaf":"0x8084888c9094989ca0a4a8acb0b4b8bcc0c4c8ccd0d4d8dce0e4e8ecf0f4f83c",
		"siblings":[
			"0x000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
			"0x8cb3cba6a9d5a5181ad2bbd6020329499585a4679d074800de21d1e3dbec8e24"
		]
	}]}`, rec.Body.String())
}

func TestInclusionProofsFromCachedLayer(t *testing.T) {
	pcid, root, nodes := zeroWitnessPiece(t)
	sectionLeaves := uint64(INCLUSION_PROOF_SECTION_SIZE) / proof.NODE_SIZE
	lastLeaf := uint64(witnessTestPadded)/proof.NODE_SIZE - 1
	body := `{"leafIndices":[` + strconv.FormatUint(sectionLeaves, 10) + `,0,` + strconv.FormatUint(lastLeaf, 10) + `]}`

	t.Run("matching data", func(t *testing.T) {
		p := newWitnessTestService(zeroPieces(), witnessTestCache{nodes: nodes})

		rec := postInclusionProofs(p, pcid.String(), body)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp inclusionProofsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Witnesses, 3)
		for i, want := range []uint64{sectionLeaves, 0, lastLeaf} {
			w := resp.Witnesses[i]
			require.Equal(t, want, w.LeafIndex)
			require.Len(t, w.Siblings, 21)
			siblings := make([][proof.NODE_SIZE]byte, len(w.Siblings))
			for j, s := range w.Siblings {
				siblings[j] = witnessTestNode(t, s)
			}
			require.True(t, proof.VerifyProof(witnessTestNode(t, w.Leaf), siblings, root, want))
		}
	})

	t.Run("public-only miss skips ACL and cache", func(t *testing.T) {
		p := newWitnessTestService(witnessTestPieces{open: func() storiface.Reader { return nil }},
			witnessTestCache{nodes: nodes, onRead: func() { t.Fatal("unexpected cache access") }})
		p.witnessACLPieces = witnessTestPieces{open: func() storiface.Reader {
			t.Fatal("unexpected ACL probe")
			return nil
		}}
		requireInclusionProofsError(t, postInclusionProofs(p, pcid.String(), body), http.StatusNotFound, INCLUSION_PROOF_NOT_FOUND)
	})

	t.Run("public copy disappears during section read", func(t *testing.T) {
		p := newWitnessTestService(witnessTestPieces{open: func() storiface.Reader {
			return &witnessTestZeros{err: os.ErrNotExist}
		}}, witnessTestCache{nodes: nodes})
		p.witnessACLPieces = zeroPieces()
		requireInclusionProofsError(t, postInclusionProofs(p, pcid.String(), body), http.StatusNotFound, INCLUSION_PROOF_NOT_FOUND)
		rec := postInclusionProofsAs(p, pcid.String(), body, "restricted")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("data that does not match the layer", func(t *testing.T) {
		flipped := witnessTestPieces{open: func() storiface.Reader {
			return &witnessTestZeros{flipAt: int64(abi.PaddedPieceSize(INCLUSION_PROOF_SECTION_SIZE).Unpadded()) + 10}
		}}
		p := newWitnessTestService(flipped, witnessTestCache{nodes: nodes})

		requireInclusionProofsError(t, postInclusionProofs(p, pcid.String(), body), http.StatusServiceUnavailable, INCLUSION_PROOF_READ_FAILED)
	})

	t.Run("layer read fails", func(t *testing.T) {
		p := newWitnessTestService(zeroPieces(), witnessTestCache{err: os.ErrNotExist})
		p.witnessACLPieces = witnessTestPieces{open: func() storiface.Reader {
			t.Fatal("a cache error must not trigger an ACL read")
			return nil
		}}

		rec := postInclusionProofsAs(p, pcid.String(), body, "restricted")
		requireInclusionProofsError(t, rec, http.StatusServiceUnavailable, INCLUSION_PROOF_READ_FAILED)
	})
}

func TestInclusionProofsReadFailure(t *testing.T) {
	p := newWitnessTestService(witnessTestPieces{open: func() storiface.Reader {
		return &witnessTestZeros{flipAt: -1, err: io.ErrClosedPipe}
	}}, nil)

	p.witnessACLPieces = examplePieces()
	rec := postInclusionProofsAs(p, inclusionProofExamplePiece, `{"leafIndices":[1]}`, "restricted")
	requireInclusionProofsError(t, rec, http.StatusServiceUnavailable, INCLUSION_PROOF_READ_FAILED)
}

// Each case runs with the only slot taken: an invalid request must be refused before it takes one.
func TestInclusionProofsInvalidRequest(t *testing.T) {
	pcid, _, nodes := zeroWitnessPiece(t)
	v1, _, err := commcid.PieceCidV1FromV2(pcid)
	require.NoError(t, err)
	tooMany := make([]string, INCLUSION_PROOF_MAX_LEAVES+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i)
	}

	for name, tc := range map[string]struct{ pieceCid, body string }{
		"piece CID v1":       {v1.String(), `{"leafIndices":[0]}`},
		"piece CID not raw":  {cid.NewCidV1(cid.DagCBOR, pcid.Hash()).String(), `{"leafIndices":[0]}`},
		"malformed body":     {pcid.String(), `{"leafIndices":`},
		"content after body": {pcid.String(), `{"leafIndices":[0]}{"leafIndices":[1]}`},
		"negative index":     {pcid.String(), `{"leafIndices":[-1]}`},
		"null index":         {pcid.String(), `{"leafIndices":[null]}`},
		"no indices":         {pcid.String(), `{"leafIndices":[]}`},
		"missing indices":    {pcid.String(), `{}`},
		"repeated index":     {pcid.String(), `{"leafIndices":[7,3,7]}`},
		"index past piece":   {inclusionProofExamplePiece, `{"leafIndices":[4]}`},
		"too many indices":   {pcid.String(), `{"leafIndices":[` + strings.Join(tooMany, ",") + `]}`},
		"index above int64":  {pcid.String(), `{"leafIndices":[18446744073709551615]}`},
	} {
		t.Run(name, func(t *testing.T) {
			p := newWitnessTestService(zeroPieces(), witnessTestCache{nodes: nodes})
			p.witnessSlots <- struct{}{}

			requireInclusionProofsError(t, postInclusionProofs(p, tc.pieceCid, tc.body), http.StatusBadRequest, INCLUSION_PROOF_INVALID_REQUEST)
		})
	}

	t.Run("oversized body", func(t *testing.T) {
		p := newWitnessTestService(zeroPieces(), witnessTestCache{nodes: nodes})
		p.witnessSlots <- struct{}{}
		body := `{"leafIndices":[0]` + strings.Repeat(" ", INCLUSION_PROOF_MAX_BODY) + `}`

		requireInclusionProofsError(t, postInclusionProofs(p, pcid.String(), body), http.StatusRequestEntityTooLarge, INCLUSION_PROOF_INVALID_REQUEST)
	})
}

func TestInclusionProofsDenylist(t *testing.T) {
	for name, tc := range map[string]struct {
		denylist witnessTestDenylist
		status   int
		code     string
	}{
		"blocked piece": {witnessTestDenylist{denied: true, ready: true}, http.StatusUnavailableForLegalReasons, INCLUSION_PROOF_BLOCKED},
		"list loading":  {witnessTestDenylist{}, http.StatusServiceUnavailable, INCLUSION_PROOF_DENYLIST_NOT_READY},
	} {
		t.Run(name, func(t *testing.T) {
			p := newWitnessTestService(examplePieces(), nil)
			p.witnessDenylist = tc.denylist

			requireInclusionProofsError(t, postInclusionProofs(p, inclusionProofExamplePiece, `{"leafIndices":[1]}`), tc.status, tc.code)
		})
	}

	t.Run("piece not listed", func(t *testing.T) {
		p := newWitnessTestService(examplePieces(), nil)
		p.witnessDenylist = witnessTestDenylist{ready: true}

		require.Equal(t, http.StatusOK, postInclusionProofs(p, inclusionProofExamplePiece, `{"leafIndices":[1]}`).Code)
	})
}

func TestInclusionProofsSlots(t *testing.T) {
	t.Run("refuses a request when all are taken", func(t *testing.T) {
		p := newWitnessTestService(examplePieces(), nil)
		p.witnessSlots <- struct{}{}

		requireInclusionProofsError(t, postInclusionProofs(p, inclusionProofExamplePiece, `{"leafIndices":[1]}`), http.StatusTooManyRequests, INCLUSION_PROOF_TOO_MANY_REQUESTS)
	})

	t.Run("frees its slot when done", func(t *testing.T) {
		p := newWitnessTestService(examplePieces(), nil)

		for range 2 {
			require.Equal(t, http.StatusOK, postInclusionProofs(p, inclusionProofExamplePiece, `{"leafIndices":[1]}`).Code)
		}
	})
}
