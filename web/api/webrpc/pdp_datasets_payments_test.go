package webrpc

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/lib/filecoinpayment"
)

func TestMonthlyIncome(t *testing.T) {
	// 86,400 epochs in 30 days: this rate pays 2.5 USDFC over them.
	rate, ok := new(big.Int).SetString("28935185185185", 10)
	require.True(t, ok)
	const head = int64(1_000_000)
	rail := func(r *big.Int, endEpoch int64) filecoinpayment.PaymentsRailView {
		return filecoinpayment.PaymentsRailView{PaymentRate: r, EndEpoch: big.NewInt(endEpoch)}
	}

	require.Equal(t, "2.500", monthlyIncome(rail(rate, 0), head))
	require.Empty(t, monthlyIncome(rail(big.NewInt(0), 0), head))
	require.Empty(t, monthlyIncome(rail(nil, 0), head))
	require.Equal(t, "2.500", monthlyIncome(rail(rate, head+1), head), "terminated, before its end epoch")
	require.Equal(t, "0", monthlyIncome(rail(rate, head), head), "end epoch reached")
	require.Equal(t, "0", monthlyIncome(rail(rate, head-1), head), "past its end epoch")
	require.Empty(t, monthlyIncome(rail(rate, head+1), 0), "terminated, chain head unknown")
}

func TestPaymentsRemaining(t *testing.T) {
	const head = int64(1_000_000)
	const lockup = int64(86400)
	noEnd := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

	require.True(t, fundsHaveNoEnd(noEnd))
	require.False(t, fundsHaveNoEnd(big.NewInt(head+lockup)))
	require.False(t, fundsHaveNoEnd(nil))

	one := paymentsRemaining(big.NewInt(head+lockup), big.NewInt(lockup), head)
	require.NotNil(t, one)
	require.Equal(t, int64(1), *one)

	zero := paymentsRemaining(big.NewInt(head-1), big.NewInt(lockup), head)
	require.NotNil(t, zero)
	require.Equal(t, int64(0), *zero)

	partial := paymentsRemaining(big.NewInt(head+lockup-1), big.NewInt(lockup), head)
	require.NotNil(t, partial)
	require.Equal(t, int64(0), *partial)

	require.Nil(t, paymentsRemaining(noEnd, big.NewInt(lockup), head))
	require.Nil(t, paymentsRemaining(nil, big.NewInt(lockup), head))
	require.Nil(t, paymentsRemaining(big.NewInt(head+lockup), big.NewInt(0), head))
	require.Nil(t, paymentsRemaining(big.NewInt(head+lockup), big.NewInt(lockup), 0))
}

func TestFundedDays(t *testing.T) {
	const head = int64(1_000_000)
	noEnd := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

	cases := []struct {
		name        string
		fundedUntil *big.Int
		head        int64
		want        *int64
	}{
		{"41 days and a bit", big.NewInt(head + 41*2880 + 100), head, new(int64(41))},
		{"less than a day", big.NewInt(head + 2879), head, new(int64(0))},
		{"already past", big.NewInt(head - 5000), head, new(int64(0))},
		{"funds with no end", noEnd, head, nil},
		{"too far out to date", big.NewInt(head + MAX_DATED_EPOCHS + 1), head, nil},
		{"unknown funded-until", nil, head, nil},
		{"unknown chain head", big.NewInt(head), 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, fundedDays(tc.fundedUntil, tc.head))
		})
	}
}
