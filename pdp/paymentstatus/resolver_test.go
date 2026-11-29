package paymentstatus

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/lib/filecoinpayment"
	"github.com/filecoin-project/curio/pdp/contract/FWSS"
)

func TestIntegration_LoadOverlayBundles_PipelineMembership(t *testing.T) {
	const (
		noRow                   = int64(930_000_000_001)
		unrequestedBeforeDelete = int64(930_000_000_002)
		operatorRequested       = int64(930_000_000_003)
		clientRequested         = int64(930_000_000_004)
		unrequestedDeleteSent   = int64(930_000_000_005)
		unrequestedDeleteQueued = int64(930_000_000_006)
		requestedTerminated     = int64(930_000_000_007)
	)
	ids := []int64{
		noRow, unrequestedBeforeDelete, operatorRequested, clientRequested,
		unrequestedDeleteSent, unrequestedDeleteQueued, requestedTerminated,
	}

	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	for _, id := range ids {
		service := fmt.Sprintf("overlay-%d", id)
		_, err := db.Exec(ctx, `INSERT INTO pdp_services (pubkey, service_label) VALUES ($1, $2)`, []byte(service), service)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `
			INSERT INTO pdp_data_sets (id, create_message_hash, service, proving_period, challenge_window, init_ready)
			VALUES ($1, $2, $3, 100, 10, FALSE)
		`, id, fmt.Sprintf("0x%064x", id), service)
		require.NoError(t, err)
	}

	var deleteTaskID int64
	err = db.QueryRow(ctx, `
		INSERT INTO harmony_task (posted_time, added_by, name)
		VALUES (NOW(), 1, 'test')
		RETURNING id
	`).Scan(&deleteTaskID)
	require.NoError(t, err)

	_, err = db.Exec(ctx, `
		INSERT INTO pdp_delete_data_set (
			id, client_requested_termination, termination_extra_data, operator_requested_deletion,
			after_delete_data_set, delete_data_set_task_id, terminated
		)
		VALUES
			($1, FALSE, NULL, FALSE, FALSE, NULL, FALSE),
			($2, FALSE, NULL, TRUE, FALSE, NULL, FALSE),
			($3, TRUE, '\x01', FALSE, FALSE, NULL, FALSE),
			($4, FALSE, NULL, FALSE, TRUE, NULL, FALSE),
			($5, FALSE, NULL, FALSE, FALSE, $7, FALSE),
			($6, FALSE, NULL, TRUE, FALSE, NULL, TRUE)
	`, unrequestedBeforeDelete, operatorRequested, clientRequested,
		unrequestedDeleteSent, unrequestedDeleteQueued, requestedTerminated, deleteTaskID)
	require.NoError(t, err)

	bundles, err := loadOverlayBundles(ctx, db, ids)
	require.NoError(t, err)

	inPipeline := make(map[int64]bool, len(bundles))
	for id, bundle := range bundles {
		inPipeline[id] = bundle.delete.InPipeline
	}
	require.Equal(t, map[int64]bool{
		noRow:                   false,
		unrequestedBeforeDelete: false,
		operatorRequested:       true,
		clientRequested:         true,
		unrequestedDeleteSent:   true,
		unrequestedDeleteQueued: true,
		requestedTerminated:     false,
	}, inPipeline)

	require.True(t, bundles[operatorRequested].delete.OperatorRequested)
	require.False(t, bundles[operatorRequested].delete.ClientRequested)
	require.True(t, bundles[clientRequested].delete.ClientRequested)
	require.False(t, bundles[clientRequested].delete.OperatorRequested)
}

func TestIntegration_AwaitingDecision(t *testing.T) {
	const (
		serviceTerminated     = int64(931_000_000_001)
		provingStopped        = int64(931_000_000_002)
		operatorRequested     = int64(931_000_000_003)
		unrequestedDeleteSent = int64(931_000_000_004)
		notRecorded           = int64(931_000_000_005)
	)

	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)

	for _, id := range []int64{serviceTerminated, provingStopped, operatorRequested, unrequestedDeleteSent, notRecorded} {
		service := fmt.Sprintf("awaiting-%d", id)
		_, err := db.Exec(ctx, `INSERT INTO pdp_services (pubkey, service_label) VALUES ($1, $2)`, []byte(service), service)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `
			INSERT INTO pdp_data_sets (id, create_message_hash, service, proving_period, challenge_window, init_ready)
			VALUES ($1, $2, $3, 100, 10, FALSE)
		`, id, fmt.Sprintf("0x%064x", id), service)
		require.NoError(t, err)
	}
	_, err = db.Exec(ctx, `UPDATE pdp_data_sets SET unrecoverable_proving_failure_epoch = 4800 WHERE id = $1`, provingStopped)
	require.NoError(t, err)

	_, err = db.Exec(ctx, `
		INSERT INTO pdp_data_set_review (data_set, service_end_epoch)
		VALUES ($1, 5000), ($2, NULL), ($3, 5100), ($4, 5200)
	`, serviceTerminated, provingStopped, operatorRequested, unrequestedDeleteSent)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `
		INSERT INTO pdp_delete_data_set (id, operator_requested_deletion, after_delete_data_set)
		VALUES ($1, TRUE, FALSE), ($2, FALSE, TRUE)
	`, operatorRequested, unrequestedDeleteSent)
	require.NoError(t, err)

	snaps, err := AwaitingDecision(ctx, db)
	require.NoError(t, err)

	type awaiting struct {
		id          int64
		status      string
		reason      string
		pdpEndEpoch int64
	}
	var got []awaiting
	for _, snap := range snaps {
		entry := awaiting{id: snap.DataSetID, status: snap.Status, reason: snap.Reason}
		if snap.PdpEndEpoch != nil {
			entry.pdpEndEpoch = *snap.PdpEndEpoch
		}
		got = append(got, entry)
	}
	require.Equal(t, []awaiting{
		{id: serviceTerminated, status: StatusTerminated, pdpEndEpoch: 5000},
		{id: provingStopped, status: StatusTerminated, reason: ReasonProvingFailure},
	}, got)
}

func TestResolveRailView(t *testing.T) {
	rail := filecoinpayment.PaymentsRailView{SettledUpTo: big.NewInt(100), EndEpoch: big.NewInt(200)}

	view, finalized, err := resolveRailView(rail, nil)
	require.NoError(t, err)
	require.False(t, finalized)
	require.Equal(t, rail, view)

	view, finalized, err = resolveRailView(rail, errors.New("execution reverted: 0x"+filecoinpayment.ErrSelectorRailInactiveOrSettled))
	require.NoError(t, err)
	require.True(t, finalized, "FilecoinPay reverts the lookup once the final settlement zeroed the rail")
	require.Equal(t, filecoinpayment.PaymentsRailView{}, view)

	_, finalized, err = resolveRailView(rail, errors.New("connection refused"))
	require.ErrorContains(t, err, "connection refused")
	require.False(t, finalized)
}

// contractCallClient answers each contract call by its packed call data.
type contractCallClient struct {
	ethchain.EthClient
	t       *testing.T
	answers map[string]contractCallAnswer
}

type contractCallAnswer struct {
	out []byte
	err error
}

func (c *contractCallClient) CallContract(_ context.Context, msg ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	c.t.Helper()
	answer, ok := c.answers[string(msg.Data)]
	require.True(c.t, ok, "unexpected contract call: %x", msg.Data)
	return answer.out, answer.err
}

// answer makes method(arg) return value, or revert with err when err is set.
func (c *contractCallClient) answer(metadata *bind.MetaData, method string, arg *big.Int, value any, err error) {
	c.t.Helper()
	parsed, perr := metadata.GetAbi()
	require.NoError(c.t, perr)
	data, perr := parsed.Pack(method, arg)
	require.NoError(c.t, perr)
	var out []byte
	if err == nil {
		out, perr = parsed.Methods[method].Outputs.Pack(value)
		require.NoError(c.t, perr)
	}
	c.answers[string(data)] = contractCallAnswer{out: out, err: err}
}

func TestResolveFromChainWithClients_RailFinalized(t *testing.T) {
	dataSetID, railID, zero := int64(7), big.NewInt(3), big.NewInt(0)
	tests := []struct {
		name          string
		getRailErr    error
		wantFinalized bool
	}{
		{name: "rail still readable"},
		{
			name:          "final settlement zeroed the rail",
			getRailErr:    errors.New("execution reverted: 0x" + filecoinpayment.ErrSelectorRailInactiveOrSettled),
			wantFinalized: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &contractCallClient{t: t, answers: map[string]contractCallAnswer{}}
			client.answer(FWSS.FilecoinWarmStorageServiceStateViewMetaData, "getDataSet", big.NewInt(dataSetID), FWSS.FilecoinWarmStorageServiceDataSetInfoView{
				PdpRailId:       railID,
				CacheMissRailId: zero,
				CdnRailId:       zero,
				Payer:           common.HexToAddress("0x10"),
				CommissionBps:   zero,
				ClientDataSetId: zero,
				PdpEndEpoch:     big.NewInt(1000),
				ProviderId:      zero,
				DataSetId:       big.NewInt(dataSetID),
			}, nil)
			client.answer(filecoinpayment.PaymentsMetaData, "getRail", railID, filecoinpayment.PaymentsRailView{
				PaymentRate:       big.NewInt(1),
				LockupPeriod:      big.NewInt(100),
				LockupFixed:       zero,
				SettledUpTo:       big.NewInt(900),
				EndEpoch:          big.NewInt(1000),
				CommissionRateBps: zero,
			}, tc.getRailErr)

			fwssView, err := FWSS.NewFilecoinWarmStorageServiceStateView(common.HexToAddress("0x01"), client)
			require.NoError(t, err)
			payments, err := filecoinpayment.NewPayments(common.HexToAddress("0x02"), client)
			require.NoError(t, err)

			snap, err := resolveFromChainWithClients(context.Background(), &chainClients{fwssView: fwssView, payments: payments}, dataSetID, 1100, overlayBundle{})
			require.NoError(t, err)
			require.Equal(t, tc.wantFinalized, snap.RailFinalized)
		})
	}
}
