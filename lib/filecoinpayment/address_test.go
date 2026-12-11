package filecoinpayment

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/filecoin-project/curio/pdp/contract"
)

// These tests set process-wide addresses; no other test in this package
// resolves an address.

func TestPaymentContractAddressReturnsTheConfiguredAddressOverTheBuildDefault(t *testing.T) {
	payments := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	contract.SetAddresses(contract.Addresses{Payments: payments})

	got, err := PaymentContractAddress()
	if err != nil || got != payments {
		t.Fatalf("PaymentContractAddress() = %s, %v; want %s, nil", got, err, payments)
	}
}

func TestPaymentContractAddressFailsWhenAddressesAreConfiguredWithoutPayments(t *testing.T) {
	// Payments left zero: the build default would point at another network's contract.
	contract.SetAddresses(contract.Addresses{USDFC: common.HexToAddress("0x00000000000000000000000000000000000000bb")})

	got, err := PaymentContractAddress()
	if err == nil {
		t.Fatalf("PaymentContractAddress() = %s, nil; want an error naming SetAddresses", got)
	}
	if want := "payment contract address not set; provide it via contract.SetAddresses"; err.Error() != want {
		t.Fatalf("PaymentContractAddress() error = %q; want %q", err, want)
	}
}
