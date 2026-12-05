package pdp

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
)

func TestVerifyDataSetForService_DeleteAndPieceDeletePending(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	ctx := t.Context()

	// Create dataset row
	_, err = db.Exec(ctx, `INSERT INTO pdp_services (pubkey, service_label) VALUES (decode('01','hex'),'svc')`)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO pdp_data_sets (id, service, create_message_hash) VALUES (42,'svc','0xhash')`)
	require.NoError(t, err)

	// Pending dataset delete blocks adds. id is TEXT, so the key must be a string.
	_, err = db.Exec(ctx, `INSERT INTO pdp_data_set_delete (id, client, set_id) VALUES ('1', '0x0', 42)`)
	require.NoError(t, err)
	err = verifyDataSetForService(ctx, db, "svc", 42)
	require.ErrorIs(t, err, ErrDataSetDeletePending)
	_, err = db.Exec(ctx, `DELETE FROM pdp_data_set_delete WHERE id = '1'`)
	require.NoError(t, err)

	// Pending piece delete blocks adds
	_, err = db.Exec(ctx, `
		WITH pp AS (
		  INSERT INTO parked_pieces (piece_cid, piece_padded_size, piece_raw_size, long_term) VALUES ('pc', 128, 96, TRUE) RETURNING id
		), ref AS (
		  INSERT INTO parked_piece_refs (piece_id, long_term) SELECT id, TRUE FROM pp RETURNING ref_id
		), pr AS (
		  INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref) SELECT 'svc', 'pc', ref_id FROM ref RETURNING id
		)
		INSERT INTO pdp_data_set_pieces (data_set, piece, piece_id, sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref, add_message_hash, add_message_index, rm_message_hash, removed)
		SELECT 42, 'pc', 7, 'pc', 0, 128, id, '0xadd', 0, '0xrm', FALSE FROM pr
	`)
	require.NoError(t, err)
	err = verifyDataSetForService(ctx, db, "svc", 42)
	require.ErrorIs(t, err, ErrDataSetPieceDeletePending)
}
