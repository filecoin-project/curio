// Package roles manages the worker and payee roles of the local PDP provider in
// the ServiceProviderRegistry. The worker key is stored in eth_keys with
// role='pdp' and signs PDP calls. The payee receives payment and may be a
// wallet that is not stored on the node.
//
// The functions take the database, an Ethereum client and, where they send, the
// Ethereum sender as arguments, so programs that embed Curio's PDP code can use
// them without the web UI.
package roles

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	logging "github.com/ipfs/go-log/v2"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/sync/errgroup"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/pdp/contract/FWSS"
	pdpwallet "github.com/filecoin-project/curio/pdp/wallet"
	"github.com/filecoin-project/curio/tasks/message"
)

var log = logging.Logger("pdp-roles")

// DefaultRetargetGas is the per-data-set gas used when estimating
// retargetDataSetPayee fails.
const DefaultRetargetGas uint64 = 400_000

// ProviderByLocalKey reads the registry record indexed by the local PDP key.
// The local key may be a former worker; Info.ServiceProvider is the current
// on-chain worker and Info.Payee the payee. A zero provider ID means the key is
// not mapped.
func ProviderByLocalKey(ctx context.Context, db *harmonydb.DB, eclient ethchain.EthClient) (contract.ServiceProviderRegistryServiceProviderInfoView, error) {
	_, info, err := localProvider(ctx, db, eclient)
	return info, err
}

// localProvider returns the local PDP address and the registry record indexed
// by it.
func localProvider(ctx context.Context, db *harmonydb.DB, eclient ethchain.EthClient) (common.Address, contract.ServiceProviderRegistryServiceProviderInfoView, error) {
	local, err := localPDPAddress(ctx, db)
	if err != nil {
		return common.Address{}, contract.ServiceProviderRegistryServiceProviderInfoView{}, err
	}
	registryAddr, err := contract.ServiceRegistryAddress()
	if err != nil {
		return common.Address{}, contract.ServiceProviderRegistryServiceProviderInfoView{}, err
	}
	registry, err := contract.NewServiceProviderRegistry(registryAddr, eclient)
	if err != nil {
		return common.Address{}, contract.ServiceProviderRegistryServiceProviderInfoView{}, err
	}
	info, err := registry.GetProviderByAddress(&bind.CallOpts{Context: ctx}, local)
	if err != nil {
		return common.Address{}, contract.ServiceProviderRegistryServiceProviderInfoView{}, err
	}
	return local, info, nil
}

func localPDPAddress(ctx context.Context, db *harmonydb.DB) (common.Address, error) {
	var existingAddress string
	err := db.QueryRow(ctx, `SELECT address FROM eth_keys WHERE role = 'pdp'`).Scan(&existingAddress)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return common.Address{}, fmt.Errorf("no PDP key found")
		}
		return common.Address{}, fmt.Errorf("failed to retrieve PDP key")
	}
	return common.HexToAddress(existingAddress), nil
}

// ChangeWorkerTx is a registry changeServiceProvider call that the payee (or the
// registry owner) signs to make NewWorker the provider's worker.
// When AlreadyOnChain is set the registry worker is already NewWorker, and To,
// Data and ChainID are empty.
type ChangeWorkerTx struct {
	ProviderID     *big.Int
	NewWorker      common.Address
	Payee          common.Address
	AlreadyOnChain bool
	To             common.Address
	Data           []byte
	ChainID        *big.Int
}

// BuildChangeWorker packs changeServiceProvider calldata that makes newWorker the
// worker of the provider found through the local PDP key. It does not send the
// transaction. The provider must be registered and active.
func BuildChangeWorker(ctx context.Context, db *harmonydb.DB, eclient ethchain.EthClient, newWorker common.Address) (*ChangeWorkerTx, error) {
	info, err := ProviderByLocalKey(ctx, db, eclient)
	if err != nil {
		return nil, err
	}
	if !isRegistered(info) {
		return nil, fmt.Errorf("provider is not registered")
	}
	if info.Info.ServiceProvider == newWorker {
		return &ChangeWorkerTx{
			ProviderID:     info.ProviderId,
			NewWorker:      newWorker,
			Payee:          info.Info.Payee,
			AlreadyOnChain: true,
		}, nil
	}
	registryAddr, err := contract.ServiceRegistryAddress()
	if err != nil {
		return nil, err
	}
	chainID, err := eclient.NetworkID(ctx)
	if err != nil {
		return nil, err
	}
	calldata, err := contract.PackChangeServiceProvider(info.ProviderId, newWorker)
	if err != nil {
		return nil, err
	}
	return &ChangeWorkerTx{
		ProviderID: info.ProviderId,
		NewWorker:  newWorker,
		Payee:      info.Info.Payee,
		To:         registryAddr,
		Data:       calldata,
		ChainID:    chainID,
	}, nil
}

// ReplaceWorkerKey stores keyMaterial (hex or a lotus wallet export) as the only
// PDP worker key, after checking that its address is the on-chain worker of the
// provider found through the current local key. It returns the stored address.
func ReplaceWorkerKey(ctx context.Context, db *harmonydb.DB, eclient ethchain.EthClient, keyMaterial string) (string, error) {
	privateKey, err := pdpwallet.ParsePrivateKeyMaterial(keyMaterial)
	if err != nil {
		return "", err
	}
	address, err := pdpwallet.AddressFromPrivateKeyBytes(privateKey)
	if err != nil {
		return "", err
	}
	info, err := ProviderByLocalKey(ctx, db, eclient)
	if err != nil {
		return "", err
	}
	if err := checkWorkerKey(info, common.HexToAddress(address)); err != nil {
		return "", err
	}
	return pdpwallet.ReplacePDPKey(ctx, db, keyMaterial)
}

// checkWorkerKey accepts addr as the worker key only if info is an active
// registered provider whose on-chain worker is addr.
func checkWorkerKey(info contract.ServiceProviderRegistryServiceProviderInfoView, addr common.Address) error {
	if !isRegistered(info) {
		return fmt.Errorf("provider is not registered")
	}
	if info.Info.ServiceProvider != addr {
		return fmt.Errorf("on-chain worker is %s, not %s; wait for the owner signature to confirm", info.Info.ServiceProvider.Hex(), addr.Hex())
	}
	return nil
}

// checkLocalWorker accepts the local PDP key for sending worker calls only if
// info is an active registered provider whose on-chain worker is local. After
// the payee rotates the worker, the local key still maps to the provider but is
// no longer its worker until the new key is imported.
func checkLocalWorker(info contract.ServiceProviderRegistryServiceProviderInfoView, local common.Address) error {
	if !isRegistered(info) {
		return fmt.Errorf("provider is not registered")
	}
	if info.Info.ServiceProvider != local {
		return fmt.Errorf("local pdp key %s is not the on-chain worker %s; import the on-chain worker key", local.Hex(), info.Info.ServiceProvider.Hex())
	}
	return nil
}

// isRegistered reports whether info is an active provider with a provider ID.
func isRegistered(info contract.ServiceProviderRegistryServiceProviderInfoView) bool {
	return info.ProviderId != nil && info.ProviderId.Sign() != 0 && info.Info.IsActive
}

// StalePayeeDataSets lists local data sets whose live FWSS payee is not payee,
// and counts those that already pay it. Terminated data sets and data sets with
// no PDP rail are omitted from both.
func StalePayeeDataSets(ctx context.Context, db *harmonydb.DB, eclient ethchain.EthClient, payee common.Address) (stale []int64, current int64, err error) {
	var ids []int64
	if err := db.Select(ctx, &ids, `SELECT id FROM pdp_data_sets ORDER BY id ASC`); err != nil {
		return nil, 0, xerrors.Errorf("list data sets: %w", err)
	}
	if len(ids) == 0 {
		return nil, 0, nil
	}
	view, err := fwssStateView(ctx, eclient)
	if err != nil {
		return nil, 0, err
	}

	results := make([]struct {
		id    int64
		stale bool
	}, len(ids))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, id := range ids {
		g.Go(func() error {
			info, err := view.GetDataSet(contract.EthCallOpts(gctx), big.NewInt(id))
			if err != nil {
				return xerrors.Errorf("data set %d: %w", id, err)
			}
			if info.PdpRailId == nil || info.PdpRailId.Sign() == 0 {
				return nil
			}
			if info.PdpEndEpoch != nil && info.PdpEndEpoch.Sign() > 0 {
				return nil
			}
			results[i].id = id
			results[i].stale = info.Payee != payee
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, 0, err
	}

	stale = make([]int64, 0)
	for _, result := range results {
		if result.id == 0 {
			continue
		}
		if result.stale {
			stale = append(stale, result.id)
			continue
		}
		current++
	}
	return stale, current, nil
}

// fwssStateView binds the FWSS read contract.
func fwssStateView(ctx context.Context, eclient ethchain.EthClient) (*FWSS.FilecoinWarmStorageServiceStateView, error) {
	fwss := contract.ContractAddresses().AllowedPublicRecordKeepers.FWSService
	if fwss == (common.Address{}) {
		return nil, fmt.Errorf("FWSS address not configured")
	}
	viewAddr, err := contract.ResolveViewAddress(ctx, fwss, eclient)
	if err != nil {
		return nil, err
	}
	view, err := FWSS.NewFilecoinWarmStorageServiceStateView(viewAddr, eclient)
	if err != nil {
		return nil, err
	}
	return view, nil
}

// RetargetEstimate is a gas estimate for one retargetDataSetPayee per data set
// whose rail still pays a previous payee.
type RetargetEstimate struct {
	DataSets   int64
	PerRailGas uint64
	TotalGas   uint64
	BaseFee    *big.Int
	Cost       *big.Int
}

// EstimateRetarget estimates the gas the on-chain worker pays to move every stale
// rail to the registry payee. The provider is found through the local PDP key.
// PerRailGas comes from estimating the first stale data set, or is
// DefaultRetargetGas if that estimate fails. Cost is TotalGas at the current
// base fee.
func EstimateRetarget(ctx context.Context, db *harmonydb.DB, eclient ethchain.EthClient) (*RetargetEstimate, error) {
	info, err := ProviderByLocalKey(ctx, db, eclient)
	if err != nil {
		return nil, err
	}
	if !isRegistered(info) {
		return nil, fmt.Errorf("provider is not registered")
	}
	worker := info.Info.ServiceProvider
	stale, _, err := StalePayeeDataSets(ctx, db, eclient, info.Info.Payee)
	if err != nil {
		return nil, err
	}

	var perRail uint64
	if len(stale) > 0 {
		perRail, err = contract.EstimateRetargetGas(ctx, eclient, worker, big.NewInt(stale[0]))
		if err != nil {
			perRail = DefaultRetargetGas
		}
	}

	header, err := eclient.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, err
	}
	baseFee := header.BaseFee
	if baseFee == nil {
		baseFee = big.NewInt(0)
	}

	totalGas := perRail * uint64(len(stale))
	return &RetargetEstimate{
		DataSets:   int64(len(stale)),
		PerRailGas: perRail,
		TotalGas:   totalGas,
		BaseFee:    baseFee,
		Cost:       new(big.Int).Mul(baseFee, new(big.Int).SetUint64(totalGas)),
	}, nil
}

// RetargetFailure is one data set whose retargetDataSetPayee could not be queued.
type RetargetFailure struct {
	DataSetID int64  `json:"dataSetId"`
	Error     string `json:"error"`
}

// RetargetResult is the outcome of one move-rails pass.
// Submitted are transaction hashes that were queued. Failed are data sets that
// were left on the previous payee; a later pass tries them again.
type RetargetResult struct {
	Submitted []string          `json:"submitted"`
	Failed    []RetargetFailure `json:"failed"`
}

// RetargetStalePayees submits retargetDataSetPayee for every data set whose rail
// still pays a previous payee. The provider is found through the
// local pdp key, which must be the on-chain worker and pays the gas. The
// Ethereum sender assigns the nonce. A data set that cannot be queued is
// recorded and the pass continues, so one payer or one settled rail does not
// block the rest.
func RetargetStalePayees(ctx context.Context, db *harmonydb.DB, eclient ethchain.EthClient, sender *message.SenderETH) (*RetargetResult, error) {
	local, info, err := localProvider(ctx, db, eclient)
	if err != nil {
		return nil, err
	}
	if err := checkLocalWorker(info, local); err != nil {
		return nil, err
	}
	stale, _, err := StalePayeeDataSets(ctx, db, eclient, info.Info.Payee)
	if err != nil {
		return nil, err
	}
	if len(stale) == 0 {
		return nil, fmt.Errorf("payment rails already pay the current payee")
	}
	fwss := contract.ContractAddresses().AllowedPublicRecordKeepers.FWSService
	if fwss == (common.Address{}) {
		return nil, fmt.Errorf("FWSS address not configured")
	}
	if sender == nil {
		return nil, fmt.Errorf("ethereum sender is not available")
	}

	from := local
	result := &RetargetResult{
		Submitted: []string{},
		Failed:    []RetargetFailure{},
	}
	for _, id := range stale {
		if err := ctx.Err(); err != nil {
			recordRetargetFailure(result, id, err)
			break
		}
		calldata, err := contract.PackRetargetDataSetPayee(big.NewInt(id))
		if err != nil {
			recordRetargetFailure(result, id, err)
			continue
		}
		tx := types.NewTransaction(0, fwss, big.NewInt(0), 0, nil, calldata)
		txHash, err := sender.Send(ctx, from, tx, "pdp-retarget-payee")
		if err != nil {
			recordRetargetFailure(result, id, err)
			continue
		}
		result.Submitted = append(result.Submitted, txHash.Hex())
	}
	return result, nil
}

// recordRetargetFailure keeps one data set on the previous payee and leaves the
// rest of the pass free to continue. err is the send or pack failure.
func recordRetargetFailure(result *RetargetResult, dataSetID int64, err error) {
	note := shortenRetargetErr(err)
	result.Failed = append(result.Failed, RetargetFailure{
		DataSetID: dataSetID,
		Error:     note,
	})
	log.Warnw("skipped payee retarget for data set", "dataSetId", dataSetID, "error", note)
}

// shortenRetargetErr returns an operator-readable form of a retarget send error.
// The caller has a non-nil error from packing or sending one data set.
func shortenRetargetErr(err error) string {
	msg := err.Error()
	const max = 300
	if len(msg) > max {
		return msg[:max]
	}
	return msg
}
