package webrpc

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/go-address"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/lib/urlhelper"
	"github.com/filecoin-project/curio/pdp/contract"
	pdpwallet "github.com/filecoin-project/curio/pdp/wallet"
	"github.com/filecoin-project/curio/tasks/indexing"

	"github.com/filecoin-project/lotus/chain/types"
	"github.com/filecoin-project/lotus/chain/types/ethtypes"
)

// Minimal ERC-20 ABI for balanceOf(address).
const erc20BalanceOfABI = `[{"inputs":[{"name":"account","type":"address"}],"name":"balanceOf","outputs":[{"name":"","type":"uint256"}],"stateMutability":"view","type":"function"}]`

// PDPService represents a PDP service
type PDPService struct {
	ID        int64  `db:"id" json:"id"`
	Name      string `db:"service_label" json:"name"`
	PubKey    []byte `db:"pubkey"`   // Stored as bytes in DB, converted to PEM string in JSON
	PubKeyStr string `json:"pubkey"` // PEM string for JSON response
}

// PDPServices retrieves the list of PDP services from the database
func (a *WebRPC) PDPServices(ctx context.Context) ([]PDPService, error) {
	services := []PDPService{}

	// Use w.deps.DB.Select to retrieve the services
	err := a.Deps.DB.Select(ctx, &services, `SELECT id, service_label, pubkey FROM pdp_services ORDER BY id ASC`)
	if err != nil {
		log.Errorf("PDPServices: failed to select services: %v", err)
		return nil, fmt.Errorf("failed to retrieve services")
	}

	// Convert pubkey bytes to PEM format string in the JSON response
	for i, svc := range services {
		pubKeyBytes := svc.PubKey

		// Encode the public key to PEM format
		block := &pem.Block{
			Type:  "PUBLIC KEY",
			Bytes: pubKeyBytes,
		}

		pemBytes := pem.EncodeToMemory(block)
		services[i].PubKeyStr = string(pemBytes)
	}

	return services, nil
}

// AddPDPService adds a new PDP service to the database
func (a *WebRPC) AddPDPService(ctx context.Context, name string, pubKey string) error {
	name = strings.TrimSpace(name)
	pubKey = strings.TrimSpace(pubKey)

	if name == "" {
		return fmt.Errorf("service name cannot be empty")
	}
	if pubKey == "" {
		return fmt.Errorf("public key cannot be empty")
	}

	// Decode the public key from PEM format
	block, _ := pem.Decode([]byte(pubKey))
	if block == nil || block.Type != "PUBLIC KEY" {
		return fmt.Errorf("failed to parse public key PEM")
	}
	pubKeyBytes := block.Bytes

	// Validate the public key
	_, err := x509.ParsePKIXPublicKey(pubKeyBytes)
	if err != nil {
		return fmt.Errorf("invalid public key: %v", err)
	}

	// Check if a service with the same name already exists
	var existingID int64
	err = a.Deps.DB.QueryRow(ctx, `SELECT id FROM pdp_services WHERE service_label = $1`, name).Scan(&existingID)
	if err == nil {
		// Service with the same name exists
		return fmt.Errorf("a service with the same name already exists")
	} else if err != pgx.ErrNoRows {
		// Some other error occurred
		log.Errorf("AddPDPService: failed to check existing service: %v", err)
		return fmt.Errorf("failed to add service")
	}

	// Insert the new PDP service into the database
	_, err = a.Deps.DB.Exec(ctx, `INSERT INTO pdp_services (service_label, pubkey) VALUES ($1, $2)`, name, pubKeyBytes)
	if err != nil {
		log.Errorf("AddPDPService: failed to insert service: %v", err)
		return fmt.Errorf("failed to add service")
	}

	return nil
}

// RemovePDPService removes a PDP service from the database
func (a *WebRPC) RemovePDPService(ctx context.Context, id int64) error {
	// Optional: Authentication and Authorization checks
	// For example, check if the user is an admin

	// Check if the service exists
	var existingID int64
	err := a.Deps.DB.QueryRow(ctx, `SELECT id FROM pdp_services WHERE id = $1`, id).Scan(&existingID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return fmt.Errorf("service with ID %d does not exist", id)
		}
		log.Errorf("RemovePDPService: failed to check existing service: %v", err)
		return fmt.Errorf("failed to remove service")
	}

	// Delete the service
	_, err = a.Deps.DB.Exec(ctx, `DELETE FROM pdp_services WHERE id = $1`, id)
	if err != nil {
		log.Errorf("RemovePDPService: failed to delete service: %v", err)
		return fmt.Errorf("failed to remove service")
	}

	return nil
}

type PDPOwnerAddress struct {
	Address string `db:"address" json:"address"`
}

func (a *WebRPC) ImportPDPKey(ctx context.Context, hexPrivateKey string) (string, error) {
	address, err := pdpwallet.ImportPDPKeyHex(ctx, a.Deps.DB, hexPrivateKey)
	if err != nil {
		log.Errorf("ImportPDPKey: failed to import key: %v", err)
		return "", err
	}
	return address, nil
}

func (a *WebRPC) CreatePDPKey(ctx context.Context) (*pdpwallet.CreatedKey, error) {
	created, err := pdpwallet.CreatePDPKey(ctx, a.Deps.DB)
	if err != nil {
		log.Errorf("CreatePDPKey: %v", err)
		return nil, err
	}
	if filAddr, err := ethToFilAddress(created.Address); err == nil {
		created.FilAddress = filAddr.String()
	}
	return created, nil
}

func (a *WebRPC) PDPKeyStatus(ctx context.Context) (pdpwallet.Status, error) {
	status, err := pdpwallet.PDPKeyStatus(ctx, a.Deps.DB)
	if err != nil {
		return status, err
	}
	return a.enrichPDPKeyStatus(ctx, status)
}

func (a *WebRPC) enrichPDPKeyStatus(ctx context.Context, status pdpwallet.Status) (pdpwallet.Status, error) {
	if !status.Configured || status.Address == "" {
		return status, nil
	}

	if filAddr, err := ethToFilAddress(status.Address); err == nil {
		status.FilAddress = filAddr.String()
	} else {
		log.Warnf("PDPKeyStatus: fil address derivation failed for %s: %v", status.Address, err)
	}

	// Chain lookups can be slow (eth RPC especially). Detach from the browser
	// RPC context and allow enough time for FIL + USDFC in parallel.
	enrichCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client, err := a.Deps.EthClient.Val()
	if err != nil {
		log.Warnf("PDPKeyStatus: eth client unavailable: %v", err)
		return status, nil
	}

	ethAddr := common.HexToAddress(status.Address)
	var (
		wg          sync.WaitGroup
		actorExists bool
		balance     *big.Int
		balanceErr  error
		usdfcBal    *big.Int
		usdfcErr    error
	)
	wg.Add(3)

	go func() {
		defer wg.Done()
		if status.FilAddress == "" {
			return
		}
		filAddr, err := address.NewFromString(status.FilAddress)
		if err != nil {
			return
		}
		act, err := a.Deps.Chain.StateGetActor(enrichCtx, filAddr, types.EmptyTSK)
		if err == nil && act != nil {
			actorExists = true
		}
	}()

	go func() {
		defer wg.Done()
		// Prefer lotus WalletBalance (f4) — usually faster/more reliable than eth BalanceAt.
		if status.FilAddress != "" {
			if filAddr, err := address.NewFromString(status.FilAddress); err == nil {
				filBal, err := a.Deps.Chain.WalletBalance(enrichCtx, filAddr)
				if err == nil {
					balance = filBal.Int
					return
				}
				log.Warnf("PDPKeyStatus: WalletBalance failed for %s, falling back to eth: %v", status.Address, err)
			}
		}
		balance, balanceErr = client.BalanceAt(enrichCtx, ethAddr, nil)
	}()

	go func() {
		defer wg.Done()
		usdfcBal, usdfcErr = erc20BalanceOf(enrichCtx, client, ethAddr)
	}()

	wg.Wait()

	if actorExists {
		status.ActorExists = true
	}
	if balanceErr != nil {
		log.Warnf("PDPKeyStatus: FIL balance lookup failed for %s: %v", status.Address, balanceErr)
	} else if balance != nil {
		status.BalanceKnown = true
		status.Balance = types.FIL(types.BigFromBytes(balance.Bytes())).Short()
		status.Funded = balance.Sign() > 0
		if status.Funded {
			status.ActorExists = true
		}
	}
	if usdfcErr != nil {
		log.Warnf("PDPKeyStatus: USDFC balance lookup failed for %s: %v", status.Address, usdfcErr)
	} else if usdfcBal != nil {
		status.UsdfcKnown = true
		status.UsdfcBalance = formatUsdfc(usdfcBal) + " USDFC"
	}
	return status, nil
}

func erc20BalanceOf(ctx context.Context, client ethchain.EthClient, account common.Address) (*big.Int, error) {
	token, err := contract.USDFCAddress()
	if err != nil {
		return nil, err
	}
	parsed, err := abi.JSON(strings.NewReader(erc20BalanceOfABI))
	if err != nil {
		return nil, xerrors.Errorf("parse erc20 abi: %w", err)
	}
	data, err := parsed.Pack("balanceOf", account)
	if err != nil {
		return nil, xerrors.Errorf("pack balanceOf: %w", err)
	}
	out, err := client.CallContract(ctx, ethereum.CallMsg{To: &token, Data: data}, nil)
	if err != nil {
		return nil, err
	}
	vals, err := parsed.Unpack("balanceOf", out)
	if err != nil {
		return nil, xerrors.Errorf("unpack balanceOf: %w", err)
	}
	if len(vals) == 0 {
		return nil, xerrors.Errorf("empty balanceOf result")
	}
	bal, ok := vals[0].(*big.Int)
	if !ok {
		return nil, xerrors.Errorf("unexpected balanceOf type %T", vals[0])
	}
	return bal, nil
}

func (a *WebRPC) ListPDPKeys(ctx context.Context) ([]string, error) {
	addresses := []string{}

	// Use a.Deps.DB.Select to retrieve the owner addresses
	err := a.Deps.DB.Select(ctx, &addresses, `SELECT address FROM eth_keys WHERE role = 'pdp' ORDER BY address ASC`)
	if err != nil {
		log.Errorf("ListPDPKeys: failed to select addresses: %v", err)
		return nil, fmt.Errorf("failed to retrieve addresses")
	}

	return addresses, nil
}

func (a *WebRPC) RemovePDPKey(ctx context.Context, ownerAddress string) error {
	ownerAddress = strings.TrimSpace(ownerAddress)
	if ownerAddress == "" {
		return fmt.Errorf("owner address cannot be empty")
	}

	// Check if the owner address exists
	var existingAddress string
	err := a.Deps.DB.QueryRow(ctx, `SELECT address FROM eth_keys WHERE address = $1 AND role = 'pdp'`, ownerAddress).Scan(&existingAddress)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("owner address %s does not exist", ownerAddress)
		}
		log.Errorf("RemovePDPKey: failed to check existing owner address: %v", err)
		return fmt.Errorf("failed to remove key")
	}

	// Delete the key
	_, err = a.Deps.DB.Exec(ctx, `DELETE FROM eth_keys WHERE address = $1 AND role = 'pdp'`, ownerAddress)
	if err != nil {
		log.Errorf("RemovePDPKey: failed to delete key: %v", err)
		return fmt.Errorf("failed to remove key")
	}

	return nil
}

type FSRegistryStatus struct {
	Address      string            `json:"address"`
	ID           int64             `json:"id"`
	Active       bool              `json:"status"`
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	Payee        string            `json:"payee"`
	PDPService   *FSPDPOffering    `json:"pdp_service"`
	Capabilities map[string]string `json:"capabilities"`
}

type FSPDPOffering struct {
	ServiceURL               string `json:"service_url"`
	MinPieceSizeInBytes      int64  `json:"min_size"`
	MaxPieceSizeInBytes      int64  `json:"max_size"`
	IpniPiece                bool   `json:"ipni_piece"`
	IpniIpfs                 bool   `json:"ipni_ipfs"`
	IpniPeerID               string `json:"ipni_peer_id"` // Base58 encoded PeerID
	StoragePricePerTibPerDay int64  `json:"price"`
	MinProvingPeriodInEpochs int64  `json:"min_proving_period"`
	Location                 string `json:"location"`
	PaymentTokenAddress      string `json:"payment_token_address"`
	CapacityGiB              int64  `json:"capacity_gib"`
	ContactEmail             string `json:"contact_email"`
}

// fsMinCapacityGiB is the smallest storage capacity a provider can advertise.
const fsMinCapacityGiB = 100

// capabilitiesToOffering converts contract capabilities to FSPDPOffering and remaining custom capabilities
func capabilitiesToOffering(keys []string, values [][]byte) (*FSPDPOffering, map[string]string) {
	offering := &FSPDPOffering{}
	customCaps := make(map[string]string)

	for i, key := range keys {
		if i >= len(values) {
			break
		}
		value := values[i]

		switch key {
		case contract.CapServiceURL:
			offering.ServiceURL = string(value)
		case contract.CapMinPieceSize:
			offering.MinPieceSizeInBytes = new(big.Int).SetBytes(value).Int64()
		case contract.CapMaxPieceSize:
			offering.MaxPieceSizeInBytes = new(big.Int).SetBytes(value).Int64()
		case contract.CapIpniPiece:
			offering.IpniPiece = true
		case contract.CapIpniIpfs:
			offering.IpniIpfs = true
		case contract.CapIpniPeerID, contract.CapIpniPeerIDDeprecated:
			offering.IpniPeerID = peer.ID(value).String() // we skip peer.IDFromBytes as it returns an error if bytes are not multihash
		case contract.CapStoragePrice:
			offering.StoragePricePerTibPerDay = new(big.Int).SetBytes(value).Int64()
		case contract.CapMinProvingPeriod:
			offering.MinProvingPeriodInEpochs = new(big.Int).SetBytes(value).Int64()
		case contract.CapLocation:
			offering.Location = string(value)
		case contract.CapPaymentToken:
			offering.PaymentTokenAddress = contract.DecodeAddressCapability(value).Hex()
		case contract.CapCapacityGiB:
			offering.CapacityGiB = new(big.Int).SetBytes(value).Int64()
		case contract.CapCapacityTiB:
			if offering.CapacityGiB == 0 { // capacityGiB wins if both are present
				offering.CapacityGiB = new(big.Int).SetBytes(value).Int64() * 1024
			}
		case contract.CapContactEmail:
			offering.ContactEmail = string(value)
		default:
			// Custom capability - encode for safe round-trip through JSON/browser
			customCaps[key] = contract.EncodeCapabilityForDisplay(value)
		}
	}

	// Default to USDFC if payment token not set or is zero address
	if offering.PaymentTokenAddress == "" || offering.PaymentTokenAddress == "0x0000000000000000000000000000000000000000" {
		if usdfcAddr, err := contract.USDFCAddress(); err == nil {
			offering.PaymentTokenAddress = usdfcAddr.Hex()
		}
	}

	return offering, customCaps
}

func (a *WebRPC) FSRegistryStatus(ctx context.Context) (*FSRegistryStatus, error) {
	pdpAddress, err := a.getPDPAddress(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get PDP address: %w", err)
	}

	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return nil, fmt.Errorf("failed to get eth client: %w", err)
	}

	registryAddr, err := contract.ServiceRegistryAddress()
	if err != nil {
		return nil, fmt.Errorf("failed to get service registry address: %w", err)
	}

	registry, err := contract.NewServiceProviderRegistry(registryAddr, eclient)
	if err != nil {
		return nil, fmt.Errorf("failed to create service registry: %w", err)
	}

	registered, err := registry.IsRegisteredProvider(&bind.CallOpts{Context: ctx}, pdpAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to check if provider is registered: %w", err)
	}

	if !registered {
		return nil, nil
	}

	pid, err := registry.GetProviderIdByAddress(&bind.CallOpts{Context: ctx}, pdpAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to get provider id: %w", err)
	}

	provider, err := registry.GetProviderByAddress(&bind.CallOpts{Context: ctx}, pdpAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to get provider: %w", err)
	}

	// Check if provider has PDP product (ProductType = 0)
	hasProduct, err := registry.ProviderHasProduct(&bind.CallOpts{Context: ctx}, pid, uint8(0))
	if err != nil {
		return nil, fmt.Errorf("failed to check if provider has product: %w", err)
	}

	// If no PDP product registered, return basic provider info only
	if !hasProduct {
		return &FSRegistryStatus{
			Address:     pdpAddress.Hex(),
			ID:          pid.Int64(),
			Active:      provider.Info.IsActive,
			Payee:       provider.Info.Payee.String(),
			Name:        provider.Info.Name,
			Description: provider.Info.Description,
			PDPService:  nil, // No product registered yet
		}, nil
	}

	// Use getProviderWithProduct to get full capability data
	providerWithProduct, err := registry.GetProviderWithProduct(&bind.CallOpts{Context: ctx}, pid, uint8(0))
	if err != nil {
		return nil, fmt.Errorf("failed to get provider with product: %w", err)
	}

	// Convert capabilities to map, separating standard PDP fields from custom capabilities
	pdpOffering, capabilities := capabilitiesToOffering(providerWithProduct.Product.CapabilityKeys, providerWithProduct.ProductCapabilityValues)

	return &FSRegistryStatus{
		Address:      pdpAddress.Hex(),
		ID:           pid.Int64(),
		Active:       provider.Info.IsActive,
		Payee:        provider.Info.Payee.String(),
		Name:         provider.Info.Name,
		Description:  provider.Info.Description,
		Capabilities: capabilities,
		PDPService:   pdpOffering,
	}, nil
}

// validateContactEmail checks an optional contact email for on-chain capability limits.
// Empty input is allowed and returns "". Non-empty values must be at most 128 bytes,
// contain one @, and have no spaces.
func validateContactEmail(contactEmail string) (string, error) {
	email := strings.TrimSpace(contactEmail)
	if email == "" {
		return "", nil
	}
	if len(email) > 128 {
		return "", fmt.Errorf("contact email cannot be longer than 128 characters")
	}
	if strings.ContainsAny(email, " \t\r\n") {
		return "", fmt.Errorf("contact email cannot contain spaces")
	}
	at := strings.IndexByte(email, '@')
	if at <= 0 || at != strings.LastIndexByte(email, '@') || at == len(email)-1 {
		return "", fmt.Errorf("contact email must contain a single @ with local and domain parts")
	}
	return email, nil
}

func (a *WebRPC) FSRegister(ctx context.Context, name, description, location string, capacityGiB int64, contactEmail string) error {
	return a.fsRegister(ctx, name, description, location, capacityGiB, contactEmail, common.Address{})
}

// FSRegisterWithPayee registers the local PDP worker with a separate payee address.
func (a *WebRPC) FSRegisterWithPayee(ctx context.Context, name, description, location string, capacityGiB int64, contactEmail, payeeAddress string) error {
	payee, err := parseExternalPayeeAddress(payeeAddress)
	if err != nil {
		return err
	}
	return a.fsRegister(ctx, name, description, location, capacityGiB, contactEmail, payee)
}

// parseExternalPayeeAddress validates the public address provided during registration.
func parseExternalPayeeAddress(input string) (common.Address, error) {
	input = strings.TrimSpace(input)
	if !strings.HasPrefix(input, "0x") || !common.IsHexAddress(input) {
		return common.Address{}, fmt.Errorf("enter a valid 0x payee wallet address")
	}

	payee := common.HexToAddress(input)
	if payee == (common.Address{}) {
		return common.Address{}, fmt.Errorf("payee wallet address cannot be zero")
	}
	hex := input[2:]
	if hex != strings.ToLower(hex) && hex != strings.ToUpper(hex) && input != payee.Hex() {
		return common.Address{}, fmt.Errorf("payee wallet address checksum is invalid")
	}
	return payee, nil
}

// fsRegister validates the offering and submits registration. A zero payee
// selects the local worker and is reserved for the single-wallet RPC.
func (a *WebRPC) fsRegister(ctx context.Context, name, description, location string, capacityGiB int64, contactEmail string, payee common.Address) error {
	if name == "" {
		return fmt.Errorf("name cannot be empty")
	}
	if description == "" {
		return fmt.Errorf("description cannot be empty")
	}

	if len(name) > 128 {
		return fmt.Errorf("name cannot be longer than 128 characters")
	}

	if len(description) > 256 {
		return fmt.Errorf("description cannot be longer than 256 characters")
	}

	if len(location) > 128 {
		return xerrors.Errorf("location must be less than 128 characters")
	}

	if capacityGiB < fsMinCapacityGiB {
		return xerrors.Errorf("storage capacity must be at least %d GiB", fsMinCapacityGiB)
	}

	contactEmail, err := validateContactEmail(contactEmail)
	if err != nil {
		return err
	}

	pdpAddress, err := a.getPDPAddress(ctx)
	if err != nil {
		return fmt.Errorf("failed to get PDP address: %w", err)
	}
	if payee == pdpAddress && payee != (common.Address{}) {
		return fmt.Errorf("external payee wallet address must differ from the PDP worker address")
	}

	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return fmt.Errorf("failed to get eth client: %w", err)
	}

	registryAddr, err := contract.ServiceRegistryAddress()
	if err != nil {
		return fmt.Errorf("failed to get service registry address: %w", err)
	}

	registry, err := contract.NewServiceProviderRegistry(registryAddr, eclient)
	if err != nil {
		return fmt.Errorf("failed to create service registry: %w", err)
	}

	registered, err := registry.IsRegisteredProvider(&bind.CallOpts{Context: ctx}, pdpAddress)
	if err != nil {
		return fmt.Errorf("failed to check if provider is registered: %w", err)
	}

	if registered {
		return xerrors.Errorf("provider is already registered")
	}

	serviceURL, err := urlhelper.GetExternalURL(&a.Deps.Cfg.HTTP)
	if err != nil {
		return xerrors.Errorf("getting external URL: %w", err)
	}

	tokenAddress, err := contract.USDFCAddress()
	if err != nil {
		return xerrors.Errorf("failed to get USDFC address: %w", err)
	}

	var peerID peer.ID
	_, err = a.Deps.DB.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
		peerID, err = indexing.PDPInitProvider(tx)
		if err != nil {
			return false, xerrors.Errorf("initializing PDP IPNI provider: %w", err)
		}
		return true, nil
	})
	if err != nil {
		return xerrors.Errorf("in transaction: %w", err)
	}

	offering := contract.PDPOfferingData{
		ServiceURL:               serviceURL.String(),
		MinPieceSizeInBytes:      big.NewInt(1024 * 1024),             // 1 MiB
		MaxPieceSizeInBytes:      big.NewInt(64 * 1024 * 1024 * 1024), // 64 GiB
		IpniPiece:                true,
		IpniIpfs:                 true,
		IpniPeerID:               []byte(peerID),
		StoragePricePerTibPerDay: big.NewInt(83333333333333333), // 2.5 USDFC per TiB per month
		MinProvingPeriodInEpochs: big.NewInt(1440),              // 12 hours
		Location:                 location,
		PaymentTokenAddress:      tokenAddress,
		CapacityGiB:              big.NewInt(capacityGiB),
		ContactEmail:             contactEmail,
	}

	err = contract.FSRegisterWithPayee(ctx, a.Deps.DB, eclient, payee, name, description, offering, nil)
	if err != nil {
		return xerrors.Errorf("failed to register storage provider with service contract: %w", err)
	}

	return nil
}

func (a *WebRPC) FSUpdateProvider(ctx context.Context, name, description string) error {
	if name == "" {
		return fmt.Errorf("name cannot be empty")
	}
	if description == "" {
		return fmt.Errorf("description cannot be empty")
	}

	if len(name) > 128 {
		return fmt.Errorf("name cannot be longer than 128 characters")
	}

	if len(description) > 256 {
		return fmt.Errorf("description cannot be longer than 256 characters")
	}

	pdpAddress, err := a.getPDPAddress(ctx)
	if err != nil {
		return fmt.Errorf("failed to get PDP address: %w", err)
	}

	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return fmt.Errorf("failed to get eth client: %w", err)
	}

	registryAddr, err := contract.ServiceRegistryAddress()
	if err != nil {
		return fmt.Errorf("failed to get service registry address: %w", err)
	}

	registry, err := contract.NewServiceProviderRegistry(registryAddr, eclient)
	if err != nil {
		return fmt.Errorf("failed to create service registry: %w", err)
	}

	registered, err := registry.IsRegisteredProvider(&bind.CallOpts{Context: ctx}, pdpAddress)
	if err != nil {
		return fmt.Errorf("failed to check if provider is registered: %w", err)
	}

	if !registered {
		return xerrors.Errorf("provider is not registered")
	}

	hash, err := contract.FSUpdateProvider(ctx, name, description, a.Deps.DB, eclient)
	if err != nil {
		return xerrors.Errorf("failed to update service provider info: %w", err)
	}

	log.Infof("FSRegister: registered PDP provider details updated with transaction %s", hash)

	return nil
}

func (a *WebRPC) FSUpdatePDP(ctx context.Context, pdpOffering *FSPDPOffering, capabilities map[string]string) error {
	if pdpOffering == nil {
		return fmt.Errorf("pdp offering cannot be empty")
	}

	if pdpOffering.ServiceURL == "" {
		return fmt.Errorf("service URL cannot be empty")
	} else {
		_, err := url.Parse(pdpOffering.ServiceURL)
		if err != nil {
			return fmt.Errorf("invalid service URL")
		}
	}

	if len(pdpOffering.Location) > 128 {
		return fmt.Errorf("location cannot be longer than 128 characters")
	}

	if pdpOffering.CapacityGiB < fsMinCapacityGiB {
		return fmt.Errorf("storage capacity must be at least %d GiB", fsMinCapacityGiB)
	}

	contactEmail, err := validateContactEmail(pdpOffering.ContactEmail)
	if err != nil {
		return err
	}
	if capabilities != nil {
		delete(capabilities, contract.CapContactEmail)
	}

	pdpAddress, err := a.getPDPAddress(ctx)
	if err != nil {
		return fmt.Errorf("failed to get PDP address: %w", err)
	}

	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return fmt.Errorf("failed to get eth client: %w", err)
	}

	registryAddr, err := contract.ServiceRegistryAddress()
	if err != nil {
		return fmt.Errorf("failed to get service registry address: %w", err)
	}

	registry, err := contract.NewServiceProviderRegistry(registryAddr, eclient)
	if err != nil {
		return fmt.Errorf("failed to create service registry: %w", err)
	}

	registered, err := registry.IsRegisteredProvider(&bind.CallOpts{Context: ctx}, pdpAddress)
	if err != nil {
		return fmt.Errorf("failed to check if provider is registered: %w", err)
	}

	if !registered {
		return xerrors.Errorf("provider is not registered")
	}

	pid, err := registry.GetProviderIdByAddress(&bind.CallOpts{Context: ctx}, pdpAddress)
	if err != nil {
		return fmt.Errorf("failed to get provider id: %w", err)
	}

	hasProduct, err := registry.ProviderHasProduct(&bind.CallOpts{Context: ctx}, pid, uint8(0))
	if err != nil {
		return fmt.Errorf("failed to check if provider has product: %w", err)
	}
	if !hasProduct {
		return xerrors.Errorf("provider does not have a PDP product")
	}

	providerWithProduct, err := registry.GetProviderWithProduct(&bind.CallOpts{Context: ctx}, pid, uint8(0))
	if err != nil {
		return fmt.Errorf("failed to get provider with product: %w", err)
	}

	currentOffering, _ := capabilitiesToOffering(providerWithProduct.Product.CapabilityKeys, providerWithProduct.ProductCapabilityValues)
	currentOffering.ServiceURL = pdpOffering.ServiceURL
	currentOffering.Location = pdpOffering.Location
	currentOffering.CapacityGiB = pdpOffering.CapacityGiB
	currentOffering.ContactEmail = contactEmail

	if currentOffering.MinPieceSizeInBytes < 127 {
		return fmt.Errorf("minimum piece size must be at least 127 bytes")
	} else if currentOffering.MaxPieceSizeInBytes < 127 {
		return fmt.Errorf("maximum piece size must be at least 127 bytes")
	} else if currentOffering.MaxPieceSizeInBytes < currentOffering.MinPieceSizeInBytes {
		return fmt.Errorf("maximum piece size must be greater than minimum piece size")
	} else if currentOffering.MaxPieceSizeInBytes > 64*1024*1024*1024 {
		return fmt.Errorf("maximum piece size must be less than 64 GiB")
	}

	if currentOffering.StoragePricePerTibPerDay < 0 {
		return fmt.Errorf("storage price per TiB per day must be greater than or equal to 0")
	}

	if currentOffering.MinProvingPeriodInEpochs < 0 {
		return fmt.Errorf("minimum proving period in epochs must be greater than or equal to 0")
	}

	var peerID peer.ID
	if currentOffering.IpniIpfs || currentOffering.IpniPiece {
		_, err := a.Deps.DB.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			peerID, err = indexing.PDPInitProvider(tx)
			if err != nil {
				return false, xerrors.Errorf("initializing PDP IPNI provider: %w", err)
			}
			return true, nil
		})
		if err != nil {
			return xerrors.Errorf("in transaction: %w", err)
		}
	}

	tokenAddress, err := contract.USDFCAddress()
	if err != nil {
		return xerrors.Errorf("failed to get USDFC address: %w", err)
	}

	offering := contract.PDPOfferingData{
		ServiceURL:               currentOffering.ServiceURL,
		MinPieceSizeInBytes:      big.NewInt(currentOffering.MinPieceSizeInBytes),
		MaxPieceSizeInBytes:      big.NewInt(currentOffering.MaxPieceSizeInBytes),
		IpniPiece:                currentOffering.IpniPiece,
		IpniIpfs:                 currentOffering.IpniIpfs,
		IpniPeerID:               []byte(peerID),
		StoragePricePerTibPerDay: big.NewInt(currentOffering.StoragePricePerTibPerDay),
		MinProvingPeriodInEpochs: big.NewInt(currentOffering.MinProvingPeriodInEpochs),
		Location:                 currentOffering.Location,
		PaymentTokenAddress:      tokenAddress,
		CapacityGiB:              big.NewInt(currentOffering.CapacityGiB),
		ContactEmail:             currentOffering.ContactEmail,
	}

	hash, err := contract.FSUpdatePDPService(ctx, a.Deps.DB, eclient, offering, capabilities)
	if err != nil {
		return xerrors.Errorf("failed to update PDP offering: %w", err)
	}

	log.Infof("FSRegister: updated PDP provider product details with transaction %s", hash)

	return nil
}

func (a *WebRPC) FSDeregister(ctx context.Context) error {
	eclient, err := a.Deps.EthClient.Val()
	if err != nil {
		return fmt.Errorf("failed to get eth client: %w", err)
	}

	hash, err := contract.FSDeregisterProvider(ctx, a.Deps.DB, eclient)
	if err != nil {
		return xerrors.Errorf("failed to deregister storage provider: %w", err)
	}

	log.Infof("FSDeregister: deregistered PDP provider with transaction %s", hash)
	return nil
}

func (a *WebRPC) getPDPAddress(ctx context.Context) (common.Address, error) {
	var existingAddress string
	err := a.Deps.DB.QueryRow(ctx, `SELECT address FROM eth_keys WHERE role = 'pdp'`).Scan(&existingAddress)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return common.Address{}, fmt.Errorf("no PDP key found")
		}
		return common.Address{}, fmt.Errorf("failed to retrieve PDP key")
	}
	return common.HexToAddress(existingAddress), nil
}

func ethToFilAddress(ethAddr string) (address.Address, error) {
	ea, err := ethtypes.ParseEthAddress(ethAddr)
	if err != nil {
		return address.Undef, err
	}
	return ea.ToFilecoinAddress()
}
