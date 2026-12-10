package pdpv0

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/pdp/contract"
)

func TestIntegration_ProcessTerminations_MissingEndEpoch(t *testing.T) {
	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	insertSent := func(clientRequested, txSuccess bool) int64 {
		t.Helper()
		dataSetID := insertFailureHandlingDataSet(t, ctx, db, failureHandlingDataSetState{InitReady: true})
		txHash := fmt.Sprintf("0x%064x", dataSetID)
		var extraData []byte
		if clientRequested {
			extraData = []byte{1}
		}
		_, err := db.Exec(ctx, `
			INSERT INTO pdp_delete_data_set (
				id, client_requested_termination, operator_requested_deletion,
				termination_extra_data, after_terminate_service, terminate_tx_hash
			)
			VALUES ($1, $2, $3, $4, TRUE, $5)
		`, dataSetID, clientRequested, !clientRequested, extraData, txHash)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `
			INSERT INTO message_waits_eth (signed_tx_hash, tx_status, tx_success)
			VALUES ($1, 'confirmed', $2)
		`, txHash, txSuccess)
		require.NoError(t, err)
		return dataSetID
	}

	removedOperator := insertSent(false, true)
	removedClient := insertSent(true, true)
	stillLive := insertSent(false, true)
	unreadable := insertSent(false, true)
	terminated := insertSent(false, true)
	failedClient := insertSent(true, false)

	view := newChainSyncViewClient(t)
	view.setDataSet(removedOperator, 0, 0)
	view.setRemoved(removedOperator)
	view.setDataSet(removedClient, 0, 0)
	view.setRemoved(removedClient)
	view.setDataSet(stillLive, 7, 0)
	view.setLive(stillLive)
	view.responses[view.callData(contract.PDPVerifierMetaData, "getNextPieceId", big.NewInt(stillLive))] =
		view.pack(contract.PDPVerifierMetaData, "getNextPieceId", big.NewInt(3))
	view.setDataSet(unreadable, 0, 0)
	view.failures[view.callData(contract.PDPVerifierMetaData, "dataSetLive", big.NewInt(unreadable))] =
		errors.New("rpc unavailable")
	// PDPVerifier is not asked about these two.
	view.setDataSet(terminated, 7, 6000)
	view.setDataSet(failedClient, 7, 0)

	require.NoError(t, processTerminations(ctx, db, terminateChainClient{view}, nil))

	for _, dataSetID := range []int64{removedOperator, removedClient} {
		row := loadTerminateTestRow(t, ctx, db, dataSetID)
		require.Equal(t, sql.NullInt64{Int64: int64(terminateTestHead), Valid: true}, row.TerminationEpoch)
		require.True(t, row.DeletionAllowed)
	}

	for _, dataSetID := range []int64{stillLive, unreadable} {
		row := loadTerminateTestRow(t, ctx, db, dataSetID)
		require.False(t, row.TerminationEpoch.Valid)
		require.False(t, row.DeletionAllowed)
	}

	row := loadTerminateTestRow(t, ctx, db, terminated)
	require.Equal(t, sql.NullInt64{Int64: 6000, Valid: true}, row.TerminationEpoch)
	require.False(t, row.DeletionAllowed)

	var left int
	require.NoError(t, db.QueryRow(ctx, `SELECT COUNT(*) FROM pdp_delete_data_set WHERE id = $1`, failedClient).Scan(&left))
	require.Zero(t, left)
}
