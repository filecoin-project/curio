package contract

import (
	"math/big"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/snadrus/must"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/build"

	"github.com/filecoin-project/lotus/chain/types"
)

type PDPContracts struct {
	PDPVerifier                common.Address
	AllowedPublicRecordKeepers RecordKeeperAddresses
}

type RecordKeeperAddresses struct {
	FWSService common.Address
	Simple     common.Address
}

// lazyValue holds a value that is loaded exactly once on first access.
type lazyValue[T any] struct {
	once  sync.Once
	value T
	err   error
}

// get loads the value on first call, then returns the cached result.
func (l *lazyValue[T]) get(loader func() (T, error)) (T, error) {
	l.once.Do(func() {
		l.value, l.err = loader()
	})
	return l.value, l.err
}

var (
	pdpContracts    lazyValue[PDPContracts]
	serviceRegistry lazyValue[common.Address]
	usdfc           lazyValue[common.Address]
)

// Addresses is the full set of PDP contract addresses for the process. It lets a
// consumer supply addresses from its own configuration (via SetAddresses) instead
// of relying on the build-tag network selection and CURIO_DEVNET_* env vars.
type Addresses struct {
	PDPVerifier     common.Address
	FWSService      common.Address
	SimpleRK        common.Address // AllowedPublicRecordKeepers.Simple; optional
	ServiceRegistry common.Address
	USDFC           common.Address
	Payments        common.Address // Filecoin Pay
}

// configured, when non-nil, overrides address resolution for the whole process;
// nil falls back to the build-type defaults / CURIO_DEVNET_* env vars.
var configured atomic.Pointer[Addresses]

// SetAddresses installs process-wide PDP contract addresses from configuration.
// Call it once at startup, before any task or handler resolves an address (later
// calls replace the value). When set it takes precedence over the build-type
// network defaults and the CURIO_DEVNET_* env vars, so consumers can source
// addresses from their own config rather than a build tag.
func SetAddresses(a Addresses) { configured.Store(&a) }

// ConfiguredPaymentsAddress returns the Filecoin Pay address given to
// SetAddresses; ok is false when SetAddresses was never called.
func ConfiguredPaymentsAddress() (addr common.Address, ok bool) {
	if c := configured.Load(); c != nil {
		return c.Payments, true
	}
	return common.Address{}, false
}

func (a RecordKeeperAddresses) List() []common.Address {
	return []common.Address{a.FWSService, a.Simple}
}

func ContractAddresses() PDPContracts {
	if c := configured.Load(); c != nil {
		return PDPContracts{
			PDPVerifier: c.PDPVerifier,
			AllowedPublicRecordKeepers: RecordKeeperAddresses{
				FWSService: c.FWSService,
				Simple:     c.SimpleRK,
			},
		}
	}
	switch build.BuildType {
	case build.BuildCalibnet:
		return PDPContracts{
			PDPVerifier: common.HexToAddress("0x85e366Cf9DD2c0aE37E963d9556F5f4718d6417C"), // PDPVerifier Proxy v3.1.0 - https://github.com/FilOzone/pdp/releases/tag/v3.1.0
			AllowedPublicRecordKeepers: RecordKeeperAddresses{
				FWSService: common.HexToAddress("0x02925630df557F957f70E112bA06e50965417CA0"), // FWSS Proxy - https://github.com/FilOzone/filecoin-services/releases/tag/v1.0.0
			},
		}
	case build.BuildMainnet:
		return PDPContracts{
			PDPVerifier: common.HexToAddress("0xBADd0B92C1c71d02E7d520f64c0876538fa2557F"), // PDPVerifier Proxy v3.1.0 - https://github.com/FilOzone/pdp/releases/tag/v3.1.0
			AllowedPublicRecordKeepers: RecordKeeperAddresses{
				FWSService: common.HexToAddress("0x8408502033C418E1bbC97cE9ac48E5528F371A9f"), // FWSS Proxy - https://github.com/FilOzone/filecoin-services/releases/tag/v1.0.0
			},
		}
	case build.Build2k, build.BuildDebug:
		result, err := pdpContracts.get(func() (PDPContracts, error) {
			pdpVerifier := os.Getenv("CURIO_DEVNET_PDP_VERIFIER_ADDRESS")
			if pdpVerifier == "" {
				return PDPContracts{}, xerrors.Errorf("PDP verifier address not configured for devnet - set CURIO_DEVNET_PDP_VERIFIER_ADDRESS env var")
			}
			fwsService := os.Getenv("CURIO_DEVNET_FWSS_ADDRESS")
			if fwsService == "" {
				return PDPContracts{}, xerrors.Errorf("FWSS address not configured for devnet - set CURIO_DEVNET_FWSS_ADDRESS env var")
			}

			contracts := PDPContracts{
				PDPVerifier: common.HexToAddress(pdpVerifier),
				AllowedPublicRecordKeepers: RecordKeeperAddresses{
					FWSService: common.HexToAddress(fwsService),
				},
			}

			// Simple record keeper is optional
			if simple := os.Getenv("CURIO_DEVNET_RECORD_KEEPER_SIMPLE_ADDRESS"); simple != "" {
				contracts.AllowedPublicRecordKeepers.Simple = common.HexToAddress(simple)
			}

			return contracts, nil
		})
		if err != nil {
			panic(err)
		}
		return result
	default:
		panic("PDP contract unknown for this network")
	}
}

const NumChallenges = 5

func SybilFee() *big.Int {
	return must.One(types.ParseFIL("0.1")).Int
}

// IsPublicService checks if a service label indicates a public service
func IsPublicService(serviceLabel string) bool {
	return serviceLabel == "public"
}

// IsRecordKeeperAllowed checks if a recordkeeper address is in the whitelist
// Returns true if the address is allowed, or if there's no whitelist for the network
func IsRecordKeeperAllowed(recordKeeper common.Address) bool {
	// Check if the recordkeeper is in the whitelist
	return slices.Contains(ContractAddresses().AllowedPublicRecordKeepers.List(), recordKeeper)
}

const ServiceRegistryMainnet = "0xf55dDbf63F1b55c3F1D4FA7e339a68AB7b64A5eB"  // ServiceProviderRegistry Proxy - https://github.com/FilOzone/filecoin-services/releases/tag/v1.0.0
const ServiceRegistryCalibnet = "0x839e5c9988e4e9977d40708d0094103c0839Ac9D" // ServiceProviderRegistry Proxy - https://github.com/FilOzone/filecoin-services/releases/tag/v1.0.0

func ServiceRegistryAddress() (common.Address, error) {
	if c := configured.Load(); c != nil {
		if c.ServiceRegistry == (common.Address{}) {
			return common.Address{}, xerrors.Errorf("service registry address not set; provide it via contract.SetAddresses")
		}
		return c.ServiceRegistry, nil
	}
	switch build.BuildType {
	case build.BuildCalibnet:
		return common.HexToAddress(ServiceRegistryCalibnet), nil
	case build.BuildMainnet:
		return common.HexToAddress(ServiceRegistryMainnet), nil
	case build.Build2k, build.BuildDebug:
		return serviceRegistry.get(func() (common.Address, error) {
			if addr := os.Getenv("CURIO_DEVNET_SERVICE_REGISTRY_ADDRESS"); addr != "" {
				return common.HexToAddress(addr), nil
			}
			return common.Address{}, xerrors.Errorf("service registry address not configured for devnet - set CURIO_DEVNET_SERVICE_REGISTRY_ADDRESS env var")
		})
	default:
		return common.Address{}, xerrors.Errorf("service registry address not set for this network %s", build.BuildTypeString()[1:])
	}
}

const USDFCAddressMainnet = "0x80B98d3aa09ffff255c3ba4A241111Ff1262F045"
const USDFCAddressCalibnet = "0xb3042734b608a1B16e9e86B374A3f3e389B4cDf0"

// Bundled FWSS state view addresses from @filoz/synapse-core/chains. Used to
// avoid an eth_call to viewContractAddress() on well-known networks.
const (
	fwssViewAddressMainnet  = "0xdDd8F083a3fe9C66547D46bee24e5AaF56BCa0ab"
	fwssViewAddressCalibnet = "0x9BF9e67e83EC8613883FDdDec4D3b38AEE937177"
)

func knownFWSSViewAddress(serviceAddr common.Address) (common.Address, bool) {
	// Addresses set through SetAddresses replace the build-type defaults, and
	// these view addresses belong to those defaults; the caller then asks the
	// service contract for its view instead.
	if configured.Load() != nil {
		return common.Address{}, false
	}
	fwssService := ContractAddresses().AllowedPublicRecordKeepers.FWSService
	if !strings.EqualFold(serviceAddr.Hex(), fwssService.Hex()) {
		return common.Address{}, false
	}
	switch build.BuildType {
	case build.BuildMainnet:
		return common.HexToAddress(fwssViewAddressMainnet), true
	case build.BuildCalibnet:
		return common.HexToAddress(fwssViewAddressCalibnet), true
	default:
		return common.Address{}, false
	}
}

func USDFCAddress() (common.Address, error) {
	if c := configured.Load(); c != nil {
		if c.USDFC == (common.Address{}) {
			return common.Address{}, xerrors.Errorf("USDFC address not set; provide it via contract.SetAddresses")
		}
		return c.USDFC, nil
	}
	switch build.BuildType {
	case build.BuildCalibnet:
		return common.HexToAddress(USDFCAddressCalibnet), nil
	case build.BuildMainnet:
		return common.HexToAddress(USDFCAddressMainnet), nil
	case build.Build2k, build.BuildDebug:
		return usdfc.get(func() (common.Address, error) {
			if addr := os.Getenv("CURIO_DEVNET_USDFC_ADDRESS"); addr != "" {
				return common.HexToAddress(addr), nil
			}
			return common.Address{}, xerrors.Errorf("USDFC address not configured for devnet - set CURIO_DEVNET_USDFC_ADDRESS env var")
		})
	default:
		return common.Address{}, xerrors.Errorf("USDFC address not set for this network %s", build.BuildTypeString()[1:])
	}
}
