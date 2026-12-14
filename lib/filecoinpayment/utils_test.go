package filecoinpayment

import (
	"errors"
	"math/big"
	"testing"

	"github.com/filecoin-project/go-state-types/builtin"
)

func TestShouldInspectRailForSettlement(t *testing.T) {
	tests := []struct {
		name string
		rail PaymentsRailInfo
		want bool
	}{
		{
			name: "active rail",
			rail: PaymentsRailInfo{RailId: big.NewInt(1)},
			want: true,
		},
		{
			name: "terminated rail with end epoch",
			rail: PaymentsRailInfo{RailId: big.NewInt(1), IsTerminated: true, EndEpoch: big.NewInt(100)},
			want: true,
		},
		{
			name: "terminated rail without end epoch",
			rail: PaymentsRailInfo{RailId: big.NewInt(1), IsTerminated: true, EndEpoch: big.NewInt(0)},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldInspectRailForSettlement(tt.rail); got != tt.want {
				t.Fatalf("shouldInspectRailForSettlement = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestRailNeedsSettlement(t *testing.T) {
	current := uint64(1_000_000)

	tests := []struct {
		name string
		rail PaymentsRailView
		want bool
	}{
		{
			name: "terminated rail retries until final settlement reaches end epoch",
			rail: PaymentsRailView{
				SettledUpTo: big.NewInt(100),
				EndEpoch:    big.NewInt(200),
			},
			want: true,
		},
		{
			name: "terminated rail at end epoch still needs finalization",
			rail: PaymentsRailView{
				SettledUpTo: big.NewInt(200),
				EndEpoch:    big.NewInt(200),
			},
			want: true,
		},
		{
			name: "active rail inside lockup horizon is not due",
			rail: PaymentsRailView{
				SettledUpTo:  new(big.Int).SetUint64(current - uint64(builtin.EpochsInDay*8)),
				LockupPeriod: big.NewInt(builtin.EpochsInDay * 30),
			},
			want: false,
		},
		{
			name: "active rail past lockup horizon is due",
			rail: PaymentsRailView{
				SettledUpTo:  new(big.Int).SetUint64(current - uint64(builtin.EpochsInDay*29) - 1),
				LockupPeriod: big.NewInt(builtin.EpochsInDay * 30),
			},
			want: true,
		},
		{
			name: "active rail at lockup horizon is not yet due",
			rail: PaymentsRailView{
				SettledUpTo:  new(big.Int).SetUint64(current - uint64(builtin.EpochsInDay*29)),
				LockupPeriod: big.NewInt(builtin.EpochsInDay * 30),
			},
			want: false,
		},
		{
			name: "active rail settled recently is not due",
			rail: PaymentsRailView{
				SettledUpTo:  new(big.Int).SetUint64(current - uint64(builtin.EpochsInDay)),
				LockupPeriod: big.NewInt(builtin.EpochsInDay * 30),
			},
			want: false,
		},
		{
			name: "short lockup period settles every pass",
			rail: PaymentsRailView{
				SettledUpTo:  big.NewInt(100),
				LockupPeriod: big.NewInt(builtin.EpochsInDay),
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := railNeedsSettlement(tt.rail, current); got != tt.want {
				t.Fatalf("railNeedsSettlement = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestDeferredSettleGas(t *testing.T) {
	t.Cleanup(func() { pruneDeferredSettleGas(nil) })

	if deferredSettleGasKnown(7, big.NewInt(100), big.NewInt(3), big.NewInt(500)) {
		t.Fatal("unrecorded rail reported known")
	}

	recordDeferredSettleGas(7, big.NewInt(100), big.NewInt(3), big.NewInt(500))
	if !deferredSettleGasKnown(7, big.NewInt(100), big.NewInt(3), big.NewInt(500)) {
		t.Fatal("recorded rail not known")
	}
	if deferredSettleGasKnown(7, big.NewInt(100), big.NewInt(4), big.NewInt(500)) {
		t.Fatal("queue growth must require a new estimate")
	}
	if deferredSettleGasKnown(7, big.NewInt(200), big.NewInt(3), big.NewInt(500)) {
		t.Fatal("settlement progress must require a new estimate")
	}
	if deferredSettleGasKnown(7, big.NewInt(100), big.NewInt(3), big.NewInt(600)) {
		t.Fatal("a later settle target must require a new estimate")
	}

	recordDeferredSettleGas(8, big.NewInt(100), big.NewInt(1), big.NewInt(500))
	pruneDeferredSettleGas(map[int64]struct{}{8: {}})
	if deferredSettleGasKnown(7, big.NewInt(100), big.NewInt(3), big.NewInt(500)) {
		t.Fatal("unseen rail not pruned")
	}
	if !deferredSettleGasKnown(8, big.NewInt(100), big.NewInt(1), big.NewInt(500)) {
		t.Fatal("seen rail pruned")
	}
}

func TestSettleStepUpTo(t *testing.T) {
	const (
		settled  = int64(1000)
		baseGas  = uint64(40_000_000)
		epochGas = uint64(42_000_000)
	)
	outOfGas := errors.New("call ran out of gas")

	// estimator prices a range at baseGas plus epochGas an epoch, and runs out
	// of gas past outOfGasAt epochs, as an estimate over the block limit does.
	estimator := func(outOfGasAt int64, calls *int) func(*big.Int) (uint64, error) {
		return func(upTo *big.Int) (uint64, error) {
			*calls++
			epochs := upTo.Int64() - settled
			if epochs > outOfGasAt {
				return 0, outOfGas
			}
			return baseGas + epochGas*uint64(epochs), nil
		}
	}
	// largest is the longest range the estimator prices within the limit.
	largest := int64((MAX_SETTLE_STEP_GAS - baseGas) / epochGas)

	t.Run("a target within the limit is kept", func(t *testing.T) {
		calls := 0
		got, err := settleStepUpTo(big.NewInt(settled), big.NewInt(settled+largest), estimator(1<<40, &calls))
		if err != nil {
			t.Fatal(err)
		}
		if got != settled+largest || calls != 1 {
			t.Fatalf("got %d after %d estimates, want %d after 1", got, calls, settled+largest)
		}
	})

	t.Run("a target over the limit is shortened to fit", func(t *testing.T) {
		calls := 0
		estimate := estimator(1<<40, &calls)
		got, err := settleStepUpTo(big.NewInt(settled), big.NewInt(settled+185), estimate)
		if err != nil {
			t.Fatal(err)
		}
		gas, _ := estimate(big.NewInt(got))
		if got <= settled || gas > MAX_SETTLE_STEP_GAS {
			t.Fatalf("settling to %d costs %d gas, over the limit %d", got, gas, MAX_SETTLE_STEP_GAS)
		}
		if got < settled+largest*9/10 {
			t.Fatalf("settling to %d leaves most of the limit unused; %d fits", got, settled+largest)
		}
	})

	t.Run("a backlog that runs out of gas is shortened to fit", func(t *testing.T) {
		calls := 0
		estimate := estimator(230, &calls)
		got, err := settleStepUpTo(big.NewInt(settled), big.NewInt(settled+25_000), estimate)
		if err != nil {
			t.Fatal(err)
		}
		gas, _ := estimate(big.NewInt(got))
		if got <= settled || gas > MAX_SETTLE_STEP_GAS {
			t.Fatalf("settling to %d costs %d gas, over the limit %d", got, gas, MAX_SETTLE_STEP_GAS)
		}
	})

	t.Run("one epoch over the limit is still settled", func(t *testing.T) {
		got, err := settleStepUpTo(big.NewInt(settled), big.NewInt(settled+40), func(*big.Int) (uint64, error) {
			return MAX_SETTLE_STEP_GAS + 1, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != settled+1 {
			t.Fatalf("got %d, want %d", got, settled+1)
		}
	})

	t.Run("one epoch that runs out of gas is an error", func(t *testing.T) {
		_, err := settleStepUpTo(big.NewInt(settled), big.NewInt(settled+40), func(*big.Int) (uint64, error) {
			return 0, outOfGas
		})
		if !errors.Is(err, outOfGas) {
			t.Fatalf("got %v, want the out of gas error", err)
		}
	})

	t.Run("any other estimate error is returned", func(t *testing.T) {
		reverted := errors.New("execution reverted")
		_, err := settleStepUpTo(big.NewInt(settled), big.NewInt(settled+40), func(*big.Int) (uint64, error) {
			return 0, reverted
		})
		if !errors.Is(err, reverted) {
			t.Fatalf("got %v, want the revert", err)
		}
	})
}

func TestActiveRailOwesNothing(t *testing.T) {
	active := PaymentsRailView{SettledUpTo: big.NewInt(1), PaymentRate: big.NewInt(0)}
	if !ActiveRailOwesNothing(active, big.NewInt(0)) {
		t.Fatal("zero rate and empty queue owes nothing")
	}
	if !ActiveRailOwesNothing(active, nil) {
		t.Fatal("nil queue is empty")
	}
	active.PaymentRate = nil
	if !ActiveRailOwesNothing(active, big.NewInt(0)) {
		t.Fatal("missing rate and empty queue owes nothing")
	}
	active.PaymentRate = big.NewInt(0)
	if ActiveRailOwesNothing(active, big.NewInt(2)) {
		t.Fatal("queued rate changes can still be owed")
	}
	active.PaymentRate = big.NewInt(5)
	if ActiveRailOwesNothing(active, big.NewInt(0)) {
		t.Fatal("positive rate is owed")
	}
	terminated := PaymentsRailView{SettledUpTo: big.NewInt(1), EndEpoch: big.NewInt(10), PaymentRate: big.NewInt(0)}
	if ActiveRailOwesNothing(terminated, big.NewInt(0)) {
		t.Fatal("terminated rail is not an empty active rail")
	}
}

func TestIsActiveRail(t *testing.T) {
	tests := []struct {
		name string
		rail PaymentsRailView
		want bool
	}{
		{name: "active with zero end epoch", rail: PaymentsRailView{SettledUpTo: big.NewInt(1), EndEpoch: big.NewInt(0)}, want: true},
		{name: "active with nil end epoch", rail: PaymentsRailView{SettledUpTo: big.NewInt(1)}, want: true},
		{name: "terminated", rail: PaymentsRailView{SettledUpTo: big.NewInt(1), EndEpoch: big.NewInt(100)}, want: false},
		{name: "missing settledUpTo", rail: PaymentsRailView{}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isActiveRail(tt.rail); got != tt.want {
				t.Fatalf("isActiveRail = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestIsTerminatedRailFinalizationTarget(t *testing.T) {
	tests := []struct {
		name   string
		rail   PaymentsRailView
		target *big.Int
		want   bool
	}{
		{
			name: "terminated rail at end epoch",
			rail: PaymentsRailView{
				SettledUpTo: big.NewInt(200),
				EndEpoch:    big.NewInt(200),
			},
			target: big.NewInt(200),
			want:   true,
		},
		{
			name: "terminated rail before end epoch",
			rail: PaymentsRailView{
				SettledUpTo: big.NewInt(100),
				EndEpoch:    big.NewInt(200),
			},
			target: big.NewInt(200),
			want:   false,
		},
		{
			name: "active rail at target",
			rail: PaymentsRailView{
				SettledUpTo: big.NewInt(200),
			},
			target: big.NewInt(200),
			want:   false,
		},
		{
			name: "terminated rail with non-end target",
			rail: PaymentsRailView{
				SettledUpTo: big.NewInt(200),
				EndEpoch:    big.NewInt(200),
			},
			target: big.NewInt(199),
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsTerminatedRailFinalizationTarget(tt.rail, tt.target); got != tt.want {
				t.Fatalf("IsTerminatedRailFinalizationTarget = %t, want %t", got, tt.want)
			}
		})
	}
}
