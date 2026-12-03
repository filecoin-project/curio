//go:build harmony_itest

package pdp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
)

func TestIntegration_AddIntent_DeduplicatesOnUniqueKey(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	// Create a service and a dataset.
	svc := "add-intent-" + time.Now().Format("150405.000")
	_, err = db.Exec(ctx, `INSERT INTO pdp_services (pubkey, service_label) VALUES (decode('01', 'hex'), $1)`, svc)
	require.NoError(t, err)
	defer func() {
		_, _ = db.Exec(ctx, `DELETE FROM pdp_services WHERE service_label = $1`, svc)
	}()

	var dataSetID uint64 = 777
	_, err = db.Exec(ctx, `
		INSERT INTO pdp_data_sets (id, service, create_message_hash)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, dataSetID, svc, "0xcreatedummy")
	require.NoError(t, err)

	// Use a deterministic extraData and its hash.
	extra := []byte("itest-extraData")
	sum := sha256.Sum256(extra)

	// First insert should create the intent.
	var id1 int64
	err = db.QueryRow(ctx, `
		INSERT INTO pdp_piece_add_intents (service, data_set, extra_data_hash)
		VALUES ($1, $2, $3)
		ON CONFLICT (service, data_set, extra_data_hash) DO NOTHING
		RETURNING id
	`, svc, dataSetID, sum[:]).Scan(&id1)
	require.NoError(t, err)
	require.Greater(t, id1, int64(0))

	// Second insert with same key should not create a new row.
	var id2 int64
	err = db.QueryRow(ctx, `
		INSERT INTO pdp_piece_add_intents (service, data_set, extra_data_hash)
		VALUES ($1, $2, $3)
		ON CONFLICT (service, data_set, extra_data_hash) DO NOTHING
		RETURNING id
	`, svc, dataSetID, sum[:]).Scan(&id2)
	require.Error(t, err, "expected no row returned on duplicate insert")

	// Fetch the existing row.
	var gotID int64
	var signed string
	err = db.QueryRow(ctx, `
		SELECT id, COALESCE(signed_hash, '') FROM pdp_piece_add_intents
		WHERE service = $1 AND data_set = $2 AND extra_data_hash = $3
	`, svc, dataSetID, sum[:]).Scan(&gotID, &signed)
	require.NoError(t, err)
	require.Equal(t, id1, gotID)
	require.Equal(t, "", signed)

	// Update signed hash and read it back.
	hash := "0x" + hex.EncodeToString([]byte{0xaa, 0xbb})
	_, err = db.Exec(ctx, `
		UPDATE pdp_piece_add_intents SET signed_hash = $1 WHERE id = $2
	`, hash, gotID)
	require.NoError(t, err)

	var verified string
	err = db.QueryRow(ctx, `
		SELECT signed_hash FROM pdp_piece_add_intents WHERE id = $1
	`, gotID).Scan(&verified)
	require.NoError(t, err)
	require.Equal(t, hash, verified)
}

