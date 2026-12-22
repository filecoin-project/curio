package pdpv0

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"
)

const pendingDeleteDataSet = int64(920_000_000_001)

// pendingDeleteEthClient answers the PDPVerifier calls that reconciling
// removals makes. A call it has no answer for fails the test.
type pendingDeleteEthClient struct {
	ethchain.EthClient
	t         *testing.T
	responses map[string][]byte
	calls     map[string]int
}

func newPendingDeleteEthClient(t *testing.T) *pendingDeleteEthClient {
	t.Helper()
	return &pendingDeleteEthClient{t: t, responses: map[string][]byte{}, calls: map[string]int{}}
}

func (c *pendingDeleteEthClient) CallContract(_ context.Context, msg ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	c.t.Helper()
	response, ok := c.responses[string(msg.Data)]
	require.True(c.t, ok, "unexpected contract call: %x", msg.Data)
	c.calls[string(msg.Data)]++
	return response, nil
}

func (c *pendingDeleteEthClient) callData(method string, args ...any) string {
	c.t.Helper()
	parsed, err := contract.PDPVerifierMetaData.GetAbi()
	require.NoError(c.t, err)
	data, err := parsed.Pack(method, args...)
	require.NoError(c.t, err)
	return string(data)
}

func (c *pendingDeleteEthClient) answer(result any, method string, args ...any) {
	c.t.Helper()
	parsed, err := contract.PDPVerifierMetaData.GetAbi()
	require.NoError(c.t, err)
	response, err := parsed.Methods[method].Outputs.Pack(result)
	require.NoError(c.t, err)
	c.responses[c.callData(method, args...)] = response
}

func insertPendingDeletePiece(t *testing.T, db *harmonydb.DB, pieceID int64, subPieces int, rmTxHash string) {
	t.Helper()
	for i := range subPieces {
		upload := newNotifyUploadFixture("pending-delete")
		insertParkedPiece(t, db, &upload, true, false, nil)
		var pdpRef int64
		err := db.QueryRow(t.Context(), `
			INSERT INTO pdp_piecerefs (service, piece_cid, piece_ref)
			VALUES ('public', $1, $2) RETURNING id`, upload.pieceCID, upload.pieceRef).Scan(&pdpRef)
		require.NoError(t, err)
		_, err = db.Exec(t.Context(), `
			INSERT INTO pdp_data_set_pieces (
				data_set, piece, add_message_hash, add_message_index, piece_id,
				sub_piece, sub_piece_offset, sub_piece_size, pdp_pieceref, rm_message_hash
			) VALUES ($1, 'pending-delete-piece', 'pending-delete-add', 0, $2, $3, $4, $5, $6, $7)`,
			pendingDeleteDataSet, pieceID, upload.pieceCID, int64(i)*notifyTestPaddedSize, notifyTestPaddedSize, pdpRef, rmTxHash)
		require.NoError(t, err)
	}
}

func loadPendingDeleteRows(t *testing.T, db *harmonydb.DB, pieceID int64) (rows, removed, tracked int) {
	t.Helper()
	err := db.QueryRow(t.Context(), `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE removed),
		       COUNT(*) FILTER (WHERE rm_message_hash IS NOT NULL)
		FROM pdp_data_set_pieces
		WHERE data_set = $1 AND piece_id = $2`, pendingDeleteDataSet, pieceID).Scan(&rows, &removed, &tracked)
	require.NoError(t, err)
	return rows, removed, tracked
}

func TestProcessPendingPieceDeletesMarksEverySubPiece(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	const (
		rmTxHash        = "pending-delete-rm"
		aggregatePiece  = int64(1)
		singlePiece     = int64(2)
		scheduledPiece  = int64(3)
		aggregateLeaves = 2
	)
	_, err = db.Exec(t.Context(), `INSERT INTO pdp_data_sets (id, create_message_hash, service) VALUES ($1, 'pending-delete-add', 'public')`, pendingDeleteDataSet)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `
		INSERT INTO message_waits_eth (signed_tx_hash, tx_status, tx_success)
		VALUES ('pending-delete-add', 'confirmed', TRUE), ($1, 'confirmed', TRUE)`, rmTxHash)
	require.NoError(t, err)
	insertPendingDeletePiece(t, db, aggregatePiece, aggregateLeaves, rmTxHash)
	insertPendingDeletePiece(t, db, singlePiece, 1, rmTxHash)
	insertPendingDeletePiece(t, db, scheduledPiece, aggregateLeaves, rmTxHash)

	client := newPendingDeleteEthClient(t)
	setID := big.NewInt(pendingDeleteDataSet)
	client.answer([]*big.Int{big.NewInt(scheduledPiece)}, "getScheduledRemovals", setID)
	client.answer(false, "pieceLive", setID, big.NewInt(aggregatePiece))
	client.answer(false, "pieceLive", setID, big.NewInt(singlePiece))
	verifier, err := contract.NewPDPVerifier(common.Address{}, client)
	require.NoError(t, err)

	// One pass must finish every removed piece: the next drain transaction
	// waits for it.
	require.NoError(t, processPendingPieceDeletes(t.Context(), db, verifier, pendingDeleteDataSet,
		[]int64{aggregatePiece, singlePiece, scheduledPiece}))

	rows, removed, tracked := loadPendingDeleteRows(t, db, aggregatePiece)
	require.Equal(t, []int{aggregateLeaves, aggregateLeaves, aggregateLeaves}, []int{rows, removed, tracked})
	rows, removed, tracked = loadPendingDeleteRows(t, db, singlePiece)
	require.Equal(t, []int{1, 1, 1}, []int{rows, removed, tracked})
	rows, removed, tracked = loadPendingDeleteRows(t, db, scheduledPiece)
	require.Equal(t, []int{aggregateLeaves, 0, aggregateLeaves}, []int{rows, removed, tracked})

	require.Equal(t, 1, client.calls[client.callData("pieceLive", setID, big.NewInt(aggregatePiece))])
}
