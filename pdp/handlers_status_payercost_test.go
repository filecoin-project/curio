package pdp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
)

func TestAddStatusEchoesPayerCost(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	p := NewPDPService(t.Context(), db, nil, nil, nil, nil, nil, nil, nil, nil)

	ctx := t.Context()
	// Seed data set and message wait + intent with payer cost.
	_, err = db.Exec(ctx, `INSERT INTO pdp_services (pubkey, service_label) VALUES (decode('01','hex'),'public')`)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO pdp_data_sets (id, service, create_message_hash) VALUES (42,'public','0xhash')`)
	require.NoError(t, err)
	// Status lookup requires 0x plus 64 hex characters.
	txh := "0x" + strings.Repeat("ab", 32)
	_, err = db.Exec(ctx, `INSERT INTO message_waits_eth (signed_tx_hash, tx_status) VALUES ($1, 'pending')`, txh)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `
		INSERT INTO pdp_piece_add_intents (service, data_set, extra_data_hash, signed_hash, payer_lockup_delta, payer_rate_delta, payer_one_time, payer_token)
		VALUES ('public', 42, decode('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','hex'), $1, 100, 10, 0, '0xdeadbeef')
	`, txh)
	require.NoError(t, err)
	// Need at least one piece_adds row so the status handler does not 404.
	_, err = db.Exec(ctx, `
		WITH pp AS (
		  INSERT INTO parked_pieces (piece_cid, piece_padded_size, piece_raw_size, long_term) VALUES ('pc', 128, 96, TRUE) RETURNING id
		), ref AS (
		  INSERT INTO parked_piece_refs (piece_id, long_term) SELECT id, TRUE FROM pp RETURNING ref_id
		), pr AS (
		  INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref) SELECT 'public', 'pc', ref_id FROM ref RETURNING id
		)
		INSERT INTO pdp_data_set_piece_adds (data_set, piece, add_message_hash, add_message_index, sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref, pieces_added, add_message_ok)
		SELECT 42, 'pc', $1, 0, 'pc', 0, 128, id, FALSE, NULL FROM pr
	`, txh)
	require.NoError(t, err)

	// Build request with chi URL params set.
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("dataSetId", "42")
	rctx.URLParams.Add("txHash", txh)
	req := httptest.NewRequest(http.MethodGet, "/pdp/data-sets/42/pieces/added/"+txh, nil)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()

	p.handleGetPieceAdditionStatus(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var body struct {
		PayerCost struct {
			LockupDelta string `json:"lockupDelta"`
			RateDelta   string `json:"rateDelta"`
			OneTime     string `json:"oneTime"`
			Token       string `json:"token"`
		} `json:"payerCost"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, "100", body.PayerCost.LockupDelta)
	require.Equal(t, "10", body.PayerCost.RateDelta)
	require.Equal(t, "0", body.PayerCost.OneTime)
	require.Equal(t, "0xdeadbeef", body.PayerCost.Token)
}
