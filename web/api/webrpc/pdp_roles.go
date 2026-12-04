package webrpc

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/pdp/roles"
	pdpwallet "github.com/filecoin-project/curio/pdp/wallet"
)

// PDPRoleStatus is the on-chain worker/payee view for the local PDP provider.
type PDPRoleStatus struct {
	Configured         bool   `json:"configured"`
	ProviderID         int64  `json:"providerId"`
	Worker             string `json:"worker"`
	Payee              string `json:"payee"`
	SameAddress        bool   `json:"sameAddress"`
	LocalWorker        string `json:"localWorker"`
	LocalWorkerMatches bool   `json:"localWorkerMatches"`
	WorkerMismatchNote string `json:"workerMismatchNote,omitempty"`
	LiveDataSets       int64  `json:"liveDataSets"`
	RailsToMove        int64  `json:"railsToMove"`
	RailsCurrent       int64  `json:"railsCurrent"`
	RailsNote          string `json:"railsNote,omitempty"`
	RegistryAddress    string `json:"registryAddress"`
	FWSSAddress        string `json:"fwssAddress"`
	ChainID            string `json:"chainId"`
}

// PDPPayeeRetargetFailure is one data set whose retargetDataSetPayee could not be queued.
type PDPPayeeRetargetFailure = roles.RetargetFailure

// PDPPayeeRetargetResult is the outcome of one move-rails pass.
type PDPPayeeRetargetResult = roles.RetargetResult

// PDPPayeeRetargetEstimate is a gas estimate for retargeting rails after an on-chain payee change.
type PDPPayeeRetargetEstimate struct {
	LiveDataSets     int64  `json:"liveDataSets"`
	PerRailGas       uint64 `json:"perRailGas"`
	TotalGas         uint64 `json:"totalGas"`
	BaseFeeWei       string `json:"baseFeeWei"`
	EstimatedCostWei string `json:"estimatedCostWei"`
	EstimatedCostFil string `json:"estimatedCostFil"`
	Note             string `json:"note"`
}

// PDPRoleStatus returns the current worker and payee for this node's PDP provider.
func (a *WebRPC) PDPRoleStatus(ctx context.Context) (*PDPRoleStatus, error) {
	status, err := a.FSRegistryStatus(ctx)
	if err != nil {
		return nil, err
	}
	out := &PDPRoleStatus{}
	if status == nil {
		return out, nil
	}

	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return nil, fmt.Errorf("eth client: %w", err)
	}
	registryAddr, err := contract.ServiceRegistryAddress()
	if err != nil {
		return nil, err
	}
	chainID, err := eclient.NetworkID(ctx)
	if err != nil {
		return nil, err
	}

	var live int64
	if err := a.Deps.DB.QueryRow(ctx, `SELECT count(*) FROM pdp_data_sets`).Scan(&live); err != nil {
		return nil, xerrors.Errorf("count data sets: %w", err)
	}

	// The local key may be a former worker after a rotation; the registry
	// record it maps to names the current worker.
	provider, err := roles.ProviderByLocalKey(ctx, a.Deps.DB, eclient)
	if err != nil {
		return nil, xerrors.Errorf("read provider: %w", err)
	}
	worker := provider.Info.ServiceProvider.Hex()
	payee := status.Payee
	out.Configured = true
	out.ProviderID = status.ID
	out.Worker = worker
	out.Payee = payee
	out.SameAddress = strings.EqualFold(worker, payee)
	out.LiveDataSets = live
	out.RegistryAddress = registryAddr.Hex()
	out.FWSSAddress = contract.ContractAddresses().AllowedPublicRecordKeepers.FWSService.Hex()
	out.ChainID = chainID.String()

	var localWorker string
	if err := a.Deps.DB.QueryRow(ctx, `SELECT address FROM eth_keys WHERE role = 'pdp' LIMIT 1`).Scan(&localWorker); err == nil {
		out.LocalWorker = localWorker
		out.LocalWorkerMatches = strings.EqualFold(localWorker, worker)
		if !out.LocalWorkerMatches {
			out.WorkerMismatchNote = "Local Curio worker key does not match the on-chain worker. Sign a worker change with the owner (payee) wallet, which is not stored on this node, or import the current worker key."
		}
	}

	stale, current, scanErr := roles.StalePayeeDataSets(ctx, a.Deps.DB, eclient, common.HexToAddress(payee))
	if scanErr != nil {
		out.RailsNote = "Could not check whether payment rails match the payee: " + scanErr.Error()
	} else {
		out.RailsToMove = int64(len(stale))
		out.RailsCurrent = current
		if len(stale) == 0 {
			out.RailsNote = "Payment rails already pay the current payee."
		} else {
			out.RailsNote = fmt.Sprintf("%d data set(s) still pay a previous payee.", len(stale))
		}
	}
	return out, nil
}

// PDPWorkerWalletTx is calldata for the payee browser wallet to submit changeServiceProvider.
type PDPWorkerWalletTx struct {
	To             string `json:"to"`
	Data           string `json:"data"`
	ChainID        string `json:"chainId"`
	FromMustBe     string `json:"fromMustBe"`
	ProviderID     int64  `json:"providerId"`
	NewWorker      string `json:"newWorker"`
	Note           string `json:"note"`
	AlreadyOnChain bool   `json:"alreadyOnChain"`
}

// PDPKeyAddress returns the Ethereum address for a worker private key.
// The key is not stored. The caller passes hex or a lotus wallet export.
func (a *WebRPC) PDPKeyAddress(ctx context.Context, keyMaterial string) (string, error) {
	privateKey, err := pdpwallet.ParsePrivateKeyMaterial(keyMaterial)
	if err != nil {
		return "", err
	}
	return pdpwallet.AddressFromPrivateKeyBytes(privateKey)
}

// ReplacePDPWorkerKey stores keyMaterial as the PDP worker in eth_keys.
// The caller has observed that this address is already the on-chain worker.
func (a *WebRPC) ReplacePDPWorkerKey(ctx context.Context, keyMaterial string) (string, error) {
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return "", fmt.Errorf("eth client: %w", err)
	}
	return roles.ReplaceWorkerKey(ctx, a.Deps.DB, eclient, keyMaterial)
}

// BuildChangeWorkerTx packs registry calldata for an owner (payee) browser wallet.
// Curio does not hold that key and does not submit this transaction.
// AlreadyOnChain is set only when the registry worker equals newWorker.
func (a *WebRPC) BuildChangeWorkerTx(ctx context.Context, newWorker string) (*PDPWorkerWalletTx, error) {
	if !common.IsHexAddress(newWorker) {
		return nil, fmt.Errorf("invalid worker address")
	}
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return nil, fmt.Errorf("eth client: %w", err)
	}
	tx, err := roles.BuildChangeWorker(ctx, a.Deps.DB, eclient, common.HexToAddress(newWorker))
	if err != nil {
		return nil, err
	}
	if tx.AlreadyOnChain {
		return &PDPWorkerWalletTx{
			FromMustBe:     tx.Payee.Hex(),
			ProviderID:     tx.ProviderID.Int64(),
			NewWorker:      tx.NewWorker.Hex(),
			AlreadyOnChain: true,
			Note:           "The registry worker is already this address. Curio can store the key.",
		}, nil
	}
	return &PDPWorkerWalletTx{
		To:             tx.To.Hex(),
		Data:           "0x" + common.Bytes2Hex(tx.Data),
		ChainID:        tx.ChainID.String(),
		FromMustBe:     tx.Payee.Hex(),
		ProviderID:     tx.ProviderID.Int64(),
		NewWorker:      tx.NewWorker.Hex(),
		AlreadyOnChain: false,
		Note:           "Sign with the owner (payee) wallet in MetaMask or Glif. That key is not stored in Curio. After confirmation, Curio stores the new worker key.",
	}, nil
}

// EstimatePayeeRetargetGas estimates FIL gas for one retargetDataSetPayee per data set
// whose rail still pays a previous payee. The caller has a registered provider.
func (a *WebRPC) EstimatePayeeRetargetGas(ctx context.Context) (*PDPPayeeRetargetEstimate, error) {
	status, err := a.FSRegistryStatus(ctx)
	if err != nil {
		return nil, err
	}
	if status == nil {
		return nil, fmt.Errorf("provider is not registered")
	}

	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return nil, err
	}
	est, err := roles.EstimateRetarget(ctx, a.Deps.DB, eclient)
	if err != nil {
		return nil, err
	}

	note := "Payment rails already pay the current payee."
	if est.DataSets > 0 {
		note = "Estimate only. The worker wallet pays gas for each data set that still pays the previous payee. A data set whose payer cannot cover lockup keeps the old rail until retried."
	}

	return &PDPPayeeRetargetEstimate{
		LiveDataSets:     est.DataSets,
		PerRailGas:       est.PerRailGas,
		TotalGas:         est.TotalGas,
		BaseFeeWei:       est.BaseFee.String(),
		EstimatedCostWei: est.Cost.String(),
		EstimatedCostFil: formatAttoFil(est.Cost),
		Note:             note,
	}, nil
}

// RetargetAllDatasetPayees submits retargetDataSetPayee for data sets that still pay a previous payee.
// The caller has a local pdp key that matches the on-chain worker; that key pays the gas.
// The Ethereum sender task assigns the nonce. A data set that cannot be queued is recorded
// and the pass continues, so one payer or one settled rail does not block the rest.
func (a *WebRPC) RetargetAllDatasetPayees(ctx context.Context) (*PDPPayeeRetargetResult, error) {
	status, err := a.FSRegistryStatus(ctx)
	if err != nil {
		return nil, err
	}
	if status == nil {
		return nil, fmt.Errorf("provider is not registered")
	}
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return nil, err
	}
	return roles.RetargetStalePayees(ctx, a.Deps.DB, eclient, a.Deps.EthSender)
}

func formatAttoFil(wei *big.Int) string {
	if wei == nil {
		return "0"
	}
	// 1 FIL = 1e18 attoFIL/wei
	rat := new(big.Rat).SetFrac(wei, big.NewInt(1e18))
	return rat.FloatString(6)
}
