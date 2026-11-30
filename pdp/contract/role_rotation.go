package contract

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/filecoin-project/curio/lib/ethchain"
)

// Minimal ABIs for payee/worker rotation. Full bindings are regenerated after the
// ServiceProviderRegistry and FWSS upgrades land; until then these fragments are enough
// to pack calldata and estimate gas.

const registryRoleRotationABI = `[
	{"type":"function","name":"changeServiceProvider","inputs":[{"name":"providerId","type":"uint256"},{"name":"newServiceProvider","type":"address"}],"outputs":[],"stateMutability":"nonpayable"}
]`

const fwssRetargetABI = `[
	{"type":"function","name":"retargetDataSetPayee","inputs":[{"name":"dataSetId","type":"uint256"}],"outputs":[],"stateMutability":"nonpayable"}
]`

func registryRoleABI() (abi.ABI, error) {
	return abi.JSON(strings.NewReader(registryRoleRotationABI))
}

func fwssRetargetParsedABI() (abi.ABI, error) {
	return abi.JSON(strings.NewReader(fwssRetargetABI))
}

// PackChangeServiceProvider builds calldata for a payee-or-owner changeServiceProvider call.
func PackChangeServiceProvider(providerID *big.Int, newWorker common.Address) ([]byte, error) {
	parsed, err := registryRoleABI()
	if err != nil {
		return nil, err
	}
	return parsed.Pack("changeServiceProvider", providerID, newWorker)
}

// PackRetargetDataSetPayee builds calldata for FWSS.retargetDataSetPayee.
func PackRetargetDataSetPayee(dataSetID *big.Int) ([]byte, error) {
	parsed, err := fwssRetargetParsedABI()
	if err != nil {
		return nil, err
	}
	return parsed.Pack("retargetDataSetPayee", dataSetID)
}

// EstimateRetargetGas estimates gas for one retargetDataSetPayee call from the worker.
func EstimateRetargetGas(ctx context.Context, ethClient ethchain.EthClient, worker common.Address, dataSetID *big.Int) (uint64, error) {
	calldata, err := PackRetargetDataSetPayee(dataSetID)
	if err != nil {
		return 0, err
	}
	addrs := ContractAddresses()
	fwss := addrs.AllowedPublicRecordKeepers.FWSService
	if fwss == (common.Address{}) {
		return 0, fmt.Errorf("FWSS address not configured")
	}
	return ethClient.EstimateGas(ctx, ethereum.CallMsg{
		From: worker,
		To:   &fwss,
		Data: calldata,
	})
}
