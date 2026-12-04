package roles

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/filecoin-project/curio/pdp/contract"
)

func TestCheckWorkerKey(t *testing.T) {
	worker := common.HexToAddress("0x1111111111111111111111111111111111111111")
	other := common.HexToAddress("0x2222222222222222222222222222222222222222")
	provider := func(id int64, active bool) contract.ServiceProviderRegistryServiceProviderInfoView {
		return contract.ServiceProviderRegistryServiceProviderInfoView{
			ProviderId: big.NewInt(id),
			Info: contract.ServiceProviderRegistryStorageServiceProviderInfo{
				ServiceProvider: worker,
				IsActive:        active,
			},
		}
	}

	tests := []struct {
		name    string
		info    contract.ServiceProviderRegistryServiceProviderInfoView
		addr    common.Address
		wantErr string
	}{
		{name: "unmapped key", info: contract.ServiceProviderRegistryServiceProviderInfoView{}, addr: worker, wantErr: "provider is not registered"},
		{name: "inactive provider", info: provider(7, false), addr: worker, wantErr: "provider is not registered"},
		{name: "key is not the on-chain worker", info: provider(7, true), addr: other, wantErr: "on-chain worker is " + worker.Hex() + ", not " + other.Hex()},
		{name: "key is the on-chain worker", info: provider(7, true), addr: worker},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkWorkerKey(tc.info, tc.addr)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestCheckLocalWorkerAfterRotation(t *testing.T) {
	oldWorker := common.HexToAddress("0x1111111111111111111111111111111111111111")
	newWorker := common.HexToAddress("0x2222222222222222222222222222222222222222")
	// The registry still maps the old worker to the provider, whose worker is
	// now newWorker.
	info := contract.ServiceProviderRegistryServiceProviderInfoView{
		ProviderId: big.NewInt(7),
		Info: contract.ServiceProviderRegistryStorageServiceProviderInfo{
			ServiceProvider: newWorker,
			IsActive:        true,
		},
	}

	err := checkLocalWorker(info, oldWorker)
	want := "local pdp key " + oldWorker.Hex() + " is not the on-chain worker " + newWorker.Hex()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if err := checkLocalWorker(info, newWorker); err != nil {
		t.Fatalf("unexpected error for the on-chain worker: %v", err)
	}
}
