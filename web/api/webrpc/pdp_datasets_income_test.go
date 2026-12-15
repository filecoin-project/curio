package webrpc

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/deps"
	"github.com/filecoin-project/curio/harmony/harmonydb"
)

func TestIntegration_PDPDataSetIncome(t *testing.T) {
	const (
		paidDataSet       = int64(930_000_000_001)
		unpaidDataSet     = int64(930_000_000_002)
		unrecordedDataSet = int64(930_000_000_003)
	)
	day := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }

	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	rpc := &WebRPC{Deps: &deps.Deps{DB: db}}

	_, err = db.Exec(ctx, `
		INSERT INTO pdp_data_set_rails (data_set, pdp_rail_id, cache_miss_rail_id, payer, created_at)
		VALUES ($1, 11, 12, '0xpayer', $2), ($3, 21, NULL, '0xpayer', $4)
	`, paidDataSet, day(23), unpaidDataSet, day(25))
	require.NoError(t, err)
	_, err = db.Exec(ctx, `
		INSERT INTO pdp_income_events (tx_hash, log_index, block_number, rail_id, data_set, kind,
		                               net_amount, operator_commission, network_fee, total_amount, settled_up_to)
		VALUES ('0xa1', 0, 100, 11, $1, 'settle', 7000000000000000000, 1000000000000000000, 500000000000000000, 8500000000000000000, 100),
		       ('0xa2', 0, 101, 12, $1, 'one_time', 6000000000000000000, 2000000000000000000, 0, NULL, NULL)
	`, paidDataSet)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `
		INSERT INTO pdp_income_gaps (from_height, to_height, recorded_at)
		VALUES (2000, 2099, $1), (3000, 3099, $2)
	`, day(24), day(26))
	require.NoError(t, err)

	income := func(id int64) *PDPDataSetIncome {
		t.Helper()
		got, err := rpc.PDPDataSetIncome(ctx, id)
		require.NoError(t, err)
		return got
	}

	require.Equal(t, &PDPDataSetIncome{}, income(paidDataSet), "nothing is recorded before the task starts")

	_, err = db.Exec(ctx, `UPDATE pdp_income_cursor SET started_at = $1 WHERE id = 1`, day(22))
	require.NoError(t, err)

	paid := income(paidDataSet)
	require.Equal(t, "13.00", paid.RecordedIncome, "settle and one-time payments on both rails")
	require.True(t, day(22).Equal(*paid.RecordedSince))
	require.Equal(t, 2, paid.MissingPeriods)

	unpaid := income(unpaidDataSet)
	require.Equal(t, "0", unpaid.RecordedIncome)
	require.NotNil(t, unpaid.RecordedSince)
	require.Equal(t, 1, unpaid.MissingPeriods, "a gap recorded before the data set's rails does not count")

	require.Equal(t, &PDPDataSetIncome{}, income(unrecordedDataSet), "no rails recorded for the data set")
}
