package itests

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	gethmath "github.com/ethereum/go-ethereum/common/math"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/fxamacker/cbor/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/go-cid"
	ipldformat "github.com/ipfs/go-ipld-format"
	logging "github.com/ipfs/go-log/v2"
	car "github.com/ipld/go-car"
	"github.com/ipld/go-car/util"
	mh "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	"github.com/yugabyte/pgx/v5"

	commcid "github.com/filecoin-project/go-fil-commcid"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/filecoin-project/go-jsonrpc"

	"github.com/filecoin-project/curio/alertmanager/curioalerting"
	"github.com/filecoin-project/curio/api"
	"github.com/filecoin-project/curio/cuhttp"
	curiodeps "github.com/filecoin-project/curio/deps"
	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/lib/cachedreader"
	"github.com/filecoin-project/curio/lib/chainsched"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/lib/hashfolder"
	"github.com/filecoin-project/curio/lib/keysmith"
	"github.com/filecoin-project/curio/lib/lazy"
	"github.com/filecoin-project/curio/lib/paths"
	"github.com/filecoin-project/curio/lib/pieceprovider"
	"github.com/filecoin-project/curio/lib/piecestore"
	"github.com/filecoin-project/curio/lib/storiface"
	"github.com/filecoin-project/curio/market/indexstore"
	"github.com/filecoin-project/curio/pdp"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/tasks/message"
	"github.com/filecoin-project/curio/tasks/pdpv0"
)

// TestFVMAnvilPDP stands up Kubuxu/fvm-anvil, deploys the FWSS stack, and runs an
// in-process Curio PDP node through provider registration, a public piece, a
// read-restricted piece, proving, and download.
//
// The scenario runs only when CURIO_ITEST_ANVIL=1. Otherwise it skips.
// Once that variable is set, a missing tool or checkout fails the test.
// scripts/ci/install-fvm-anvil-pdp.sh installs the pinned binaries and checkouts.
// When CURIO_FWSS_SNAPSHOT_DIR holds a snapshot whose STAMP matches
// CURIO_FWSS_SNAPSHOT_STAMP, the test boots fvm-anvil from that checkpoint
// and skips the Foundry deploy. Otherwise it deploys FWSS and exports one.
//
//	CURIO_ITEST_ANVIL=1 \
//	FVM_ANVIL=/path/to/fvm-anvil \
//	FVM_ANVIL_SRC=/path/to/fvm-anvil \
//	FVM_ANVIL_ACTOR_BUNDLE=/path/to/builtin-actors-mainnet.car \
//	FILECOIN_SERVICES_CONTRACTS=/path/to/service_contracts \
//	go test -tags='debug,fvm,nosupraseal' -timeout 90m -count=1 -v \
//	  ./itests/fvm_anvil_pdp_test.go -run 'TestFVMAnvilPDP|TestFWSSExtraDataRoundTrip'
//
// FVM_ANVIL_SRC is the fvm-anvil checkout (tests/curio/deploy_fwss.py).
// FILECOIN_SERVICES_CONTRACTS is the service_contracts directory deploy_fwss.py
// builds. Both must be git checkouts on a cache miss. forge, cast, evm,
// python3, make, and git must be on PATH for that deploy. A snapshot hit needs
// only fvm-anvil and the actor bundle. The itest database is the shared
// template on 127.0.0.1:5432 (database, user, and password yugabyte).
func TestFVMAnvilPDP(t *testing.T) {
	if os.Getenv("CURIO_ITEST_ANVIL") != "1" {
		t.Skip("Anvil run skipped, use CURIO_ITEST_ANVIL=1 to enable")
	}
	started := time.Now()
	phase := started
	logPhase := func(name string) {
		t.Helper()
		now := time.Now()
		t.Logf("phase %s: %s (total %s)", name, now.Sub(phase).Round(time.Millisecond), now.Sub(started).Round(time.Millisecond))
		phase = now
	}
	for _, level := range []string{"pdpv0", "pdp", "curio/chainsched", "message"} {
		_ = logging.SetLogLevel(level, "info")
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	bin := anvilBinary(t)
	work := t.TempDir()
	var manifest fwssManifest
	var rpcBase, priv string
	if snapshot, manifestPath, ok := fwssSnapshot(); ok {
		rpcBase, priv = startAnvil(t, ctx, bin, work, snapshot)
		logPhase("anvil")
		manifest = readFWSSManifest(t, manifestPath)
		info, err := os.Stat(snapshot)
		require.NoError(t, err)
		t.Logf("loaded FWSS snapshot %s (%d bytes)", snapshot, info.Size())
		logPhase("deploy")
	} else {
		src := requireDirEnv(t, "FVM_ANVIL_SRC")
		contracts := requireDirEnv(t, "FILECOIN_SERVICES_CONTRACTS")
		script := filepath.Join(src, "tests", "curio", "deploy_fwss.py")
		if _, err := os.Stat(script); err != nil {
			t.Fatalf("FVM_ANVIL_SRC %s has no tests/curio/deploy_fwss.py", src)
		}
		if _, err := os.Stat(filepath.Join(contracts, "foundry.toml")); err != nil {
			t.Fatalf("FILECOIN_SERVICES_CONTRACTS %s has no foundry.toml", contracts)
		}
		for _, tool := range []string{"python3", "forge", "cast", "evm", "make", "git"} {
			if _, err := exec.LookPath(tool); err != nil {
				t.Fatalf("%s is not on PATH", tool)
			}
		}
		if dir := os.Getenv("CURIO_FWSS_SNAPSHOT_DIR"); dir != "" {
			t.Logf("FWSS snapshot miss in %s; deploying", dir)
		}
		rpcBase, priv = startAnvil(t, ctx, bin, work, "")
		logPhase("anvil")
		manifest = deployFWSS(t, ctx, script, withRPCV1(rpcBase), priv, contracts, work)
		exportFWSSSnapshot(t, ctx, bin, rpcBase, filepath.Join(work, "manifest.json"))
		logPhase("deploy")
	}
	rpc := withRPCV1(rpcBase)
	eth, err := ethclient.Dial(rpc)
	require.NoError(t, err)
	t.Cleanup(eth.Close)
	wrapped := &ethchain.ChainErrorWrap{EthClient: eth}

	contract.SetAddresses(contract.Addresses{
		PDPVerifier:     common.HexToAddress(manifest.Contracts.PDP),
		FWSService:      common.HexToAddress(manifest.Contracts.FWSS),
		ServiceRegistry: common.HexToAddress(manifest.Contracts.Registry),
		Payments:        common.HexToAddress(manifest.Contracts.Payments),
		USDFC:           common.HexToAddress(manifest.Contracts.Token),
	})

	key, err := crypto.HexToECDSA(strings.TrimPrefix(priv, "0x"))
	require.NoError(t, err)
	from := crypto.PubkeyToAddress(key.PublicKey)
	chainID, err := eth.ChainID(ctx)
	require.NoError(t, err)

	db, err := harmonydb.NewFromConfigWithITestID(t)
	if err != nil {
		t.Fatalf("itest database: %v (expects the shared itest Postgres template on 127.0.0.1:5432, database/user/password yugabyte)", err)
	}
	_, err = db.Exec(ctx, `INSERT INTO eth_keys (address, private_key, role) VALUES ($1, $2, 'pdp')`, from.Hex(), crypto.FromECDSA(key))
	require.NoError(t, err)

	token := common.HexToAddress(manifest.Contracts.Token)
	payments := common.HexToAddress(manifest.Contracts.Payments)
	fwss := common.HexToAddress(manifest.Contracts.FWSS)
	deposit := new(big.Int).Mul(big.NewInt(50), big.NewInt(1e18))
	fundFilecoinPay(t, ctx, eth, key, chainID, token, payments, fwss, from, deposit)

	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serviceURL := "http://" + httpLn.Addr().String()
	require.NoError(t, contract.FSRegister(ctx, db, wrapped, "fvm-anvil PDP", "Local writable PDP acceptance", contract.PDPOfferingData{
		ServiceURL:               serviceURL,
		MinPieceSizeInBytes:      big.NewInt(128),
		MaxPieceSizeInBytes:      big.NewInt(32 << 20),
		StoragePricePerTibPerDay: big.NewInt(1),
		MinProvingPeriodInEpochs: big.NewInt(60),
		Location:                 "local",
		PaymentTokenAddress:      token,
	}, nil))
	waitRegistered(t, ctx, wrapped, from)
	logPhase("register")

	chainAPI := dialFilecoin(t, ctx, rpc)
	node := startPDPNode(t, ctx, db, wrapped, chainAPI, httpLn)
	payee := providerPayee(t, ctx, wrapped, from)

	publicRaw := bytes.Repeat([]byte{0xab}, 256)
	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	privateRaw := feeCAR(t, crypto.PubkeyToAddress(ownerKey.PublicKey))
	publicV1, publicV2 := pieceCIDs(t, publicRaw)
	privateV1, privateV2 := pieceCIDs(t, privateRaw)

	publicID := createDataSet(t, ctx, db, node.URL, key, chainID, fwss, from, payee, 1001, pdp.DATASET_READ_PUBLIC)
	privateID := createDataSet(t, ctx, db, node.URL, key, chainID, fwss, from, payee, 1003, pdp.DATASET_READ_RESTRICTED)
	uploadPiece(t, node.URL, publicV2, publicRaw)
	uploadPiece(t, node.URL, privateV2, privateRaw)
	addPiece(t, node.URL, key, chainID, fwss, publicID, 1001, 1002, publicV2)
	addPiece(t, node.URL, key, chainID, fwss, privateID, 1003, 1004, privateV2)

	assertPublicDownload(t, node.URL, publicV1, publicRaw)
	assertPrivateHidden(t, node.URL, privateV1, privateV2)
	assertPrivateDownload(t, node.URL, ownerKey, privateV2, privateRaw, chainID)
	logPhase("upload-download")

	waitPiecesReady(t, ctx, db, chainAPI, publicID, privateID)
	logPhase("pieces-ready")
	waitProved(t, ctx, db, wrapped, chainAPI)
	logPhase("proved")
}

// TestFWSSExtraDataRoundTrip checks the EIP-712 payload the chain scenario signs.
// Curio's create watcher reads the same ABI shape.
func TestFWSSExtraDataRoundTrip(t *testing.T) {
	key, err := crypto.HexToECDSA("ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80")
	require.NoError(t, err)
	from := crypto.PubkeyToAddress(key.PublicKey)
	fwss := common.HexToAddress("0x2222222222222222222222222222222222222222")
	chainID := big.NewInt(31415926)
	cidBytes := []byte{0x01, 0x55, 0x91, 0x20, 0x24}

	for _, read := range []string{pdp.DATASET_READ_PUBLIC, pdp.DATASET_READ_RESTRICTED} {
		extra := mustCreateExtra(t, key, chainID, fwss, from, from, big.NewInt(1001), read)
		id, err := pdp.DecodeFWSSCreateIdentity(extra)
		require.NoError(t, err)
		require.Equal(t, from, id.Payer)
		require.Equal(t, []string{"read"}, id.MetadataKeys)
		require.Equal(t, []string{read}, id.MetadataValues)
		require.Equal(t, read == pdp.DATASET_READ_RESTRICTED, id.ReadRestricted())
	}
	add := mustAddExtra(t, key, chainID, fwss, big.NewInt(1001), big.NewInt(1002), cidBytes)
	require.NotEmpty(t, add)
}

type fwssManifest struct {
	Contracts struct {
		PDP      string `json:"pdp"`
		FWSS     string `json:"fwss"`
		Registry string `json:"registry"`
		Payments string `json:"payments"`
		Token    string `json:"token"`
		View     string `json:"view"`
	} `json:"contracts"`
}

type anvilConfig struct {
	PrivateKeys []string `json:"private_keys"`
	RPCURL      string   `json:"rpc_url"`
}

type pdpHTTP struct {
	URL string
}

func anvilBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("FVM_ANVIL"); p != "" {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("FVM_ANVIL=%s: %v", p, err)
		}
		return p
	}
	p, err := exec.LookPath("fvm-anvil")
	if err != nil {
		t.Fatal("fvm-anvil is not on PATH and FVM_ANVIL is unset")
	}
	return p
}

func requireDirEnv(t *testing.T, name string) string {
	t.Helper()
	p := os.Getenv(name)
	if p == "" {
		t.Fatalf("%s is unset", name)
	}
	info, err := os.Stat(p)
	if err != nil || !info.IsDir() {
		t.Fatalf("%s=%s is not a directory", name, p)
	}
	return p
}

// fvmAnvilDefaultMnemonic is the mnemonic fvm-anvil uses when --mnemonic is
// omitted on a fresh chain. A checkpoint writes private keys only when
// --mnemonic is set, and the derived accounts must match the archive.
const fvmAnvilDefaultMnemonic = "test test test test test test test test test test test junk"

func fwssSnapshot() (snapshot, manifest string, ok bool) {
	dir := os.Getenv("CURIO_FWSS_SNAPSHOT_DIR")
	stamp := os.Getenv("CURIO_FWSS_SNAPSHOT_STAMP")
	if dir == "" || stamp == "" {
		return "", "", false
	}
	body, err := os.ReadFile(filepath.Join(dir, "STAMP"))
	if err != nil || strings.TrimSpace(string(body)) != stamp {
		return "", "", false
	}
	snapshot = filepath.Join(dir, "fwss.car")
	manifest = filepath.Join(dir, "manifest.json")
	if _, err := os.Stat(snapshot); err != nil {
		return "", "", false
	}
	if _, err := os.Stat(manifest); err != nil {
		return "", "", false
	}
	return snapshot, manifest, true
}

func readFWSSManifest(t *testing.T, path string) fwssManifest {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var manifest fwssManifest
	require.NoError(t, json.Unmarshal(body, &manifest))
	if manifest.Contracts.PDP == "" || manifest.Contracts.FWSS == "" || manifest.Contracts.Registry == "" || manifest.Contracts.Payments == "" || manifest.Contracts.Token == "" {
		t.Fatalf("snapshot manifest is missing contract addresses: %s", body)
	}
	t.Logf("FWSS snapshot contracts %s PDP %s registry %s", manifest.Contracts.FWSS, manifest.Contracts.PDP, manifest.Contracts.Registry)
	return manifest
}

func exportFWSSSnapshot(t *testing.T, ctx context.Context, bin, rpcBase, manifestPath string) {
	t.Helper()
	dir := os.Getenv("CURIO_FWSS_SNAPSHOT_DIR")
	stamp := os.Getenv("CURIO_FWSS_SNAPSHOT_STAMP")
	if dir == "" || stamp == "" {
		t.Log("CURIO_FWSS_SNAPSHOT_DIR is unset; not exporting an FWSS snapshot")
		return
	}
	require.NoError(t, os.MkdirAll(dir, 0o755))
	partial := filepath.Join(dir, "fwss.car.partial")
	require.NoError(t, os.RemoveAll(partial))
	ectx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ectx, bin, "export-state", "--rpc-url", rpcBase, "--output", partial)
	var stderr bytes.Buffer
	cmd.Stdout = &stderr
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("fvm-anvil export-state: %v\n%s", err, stderr.String())
	}
	require.NoError(t, os.Rename(partial, filepath.Join(dir, "fwss.car")))
	body, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), body, 0o644))
	// STAMP is last so a reader never treats a partial export as a hit.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "STAMP"), []byte(stamp+"\n"), 0o644))
	info, err := os.Stat(filepath.Join(dir, "fwss.car"))
	require.NoError(t, err)
	t.Logf("exported FWSS snapshot %s (%d bytes)", filepath.Join(dir, "fwss.car"), info.Size())
}

func startAnvil(t *testing.T, ctx context.Context, bin, work, snapshot string) (rpcURL, privateKey string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	cfgPath := filepath.Join(work, "anvil.json")
	logPath := filepath.Join(work, "anvil.log")
	logf, err := os.Create(logPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logf.Close() })

	args := []string{
		"--host", "127.0.0.1",
		"--port", fmt.Sprint(port),
		"--chain-id", "31415926",
		"--block-time", "1",
		"--mixed-mining",
		"--config-out", cfgPath,
	}
	if snapshot != "" {
		// --timestamp, --number, and --block-base-fee-per-gas conflict with
		// --state. The checkpoint keeps those values. --mnemonic is required
		// or the restored config has no private keys.
		args = append(args, "--state", snapshot, "--mnemonic", fvmAnvilDefaultMnemonic)
	} else {
		args = append(args, "--balance", "10000", "--timestamp", fmt.Sprint(time.Now().Unix()))
	}
	if bundle := os.Getenv("FVM_ANVIL_ACTOR_BUNDLE"); bundle != "" {
		args = append(args, "--actor-bundle", bundle)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = logf
	cmd.Stderr = logf
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	// Wait owns ProcessState. The startup loop reads the exit only from this channel.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.Now().Add(2 * time.Minute)
	for {
		if time.Now().After(deadline) {
			tail, _ := os.ReadFile(logPath)
			t.Fatalf("fvm-anvil did not write %s\n%s", cfgPath, tail)
		}
		body, err := os.ReadFile(cfgPath)
		if err == nil && len(body) > 0 {
			var cfg anvilConfig
			require.NoError(t, json.Unmarshal(body, &cfg))
			if cfg.RPCURL == "" || len(cfg.PrivateKeys) == 0 {
				t.Fatalf("anvil config missing rpc_url or private_keys: %s", body)
			}
			key := strings.TrimPrefix(strings.TrimSpace(cfg.PrivateKeys[0]), "0x")
			if len(key) != 64 {
				t.Fatalf("anvil private key is not 32 hex bytes: %s", cfg.PrivateKeys[0])
			}
			waitAnvilRPC(t, ctx, cfg.RPCURL, logPath)
			return cfg.RPCURL, "0x" + key
		}
		select {
		case waitErr := <-exited:
			tail, _ := os.ReadFile(logPath)
			t.Fatalf("fvm-anvil exited before serving: %v\n%s", waitErr, tail)
		default:
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func waitAnvilRPC(t *testing.T, ctx context.Context, rpcURL, logPath string) {
	t.Helper()
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	endpoint := withRPCV1(rpcURL)
	for {
		probe, err := ethclient.Dial(endpoint)
		if err == nil {
			id, idErr := probe.ChainID(ready)
			probe.Close()
			if idErr == nil {
				if id.Uint64() != 31415926 {
					t.Fatalf("fvm-anvil chain id %s, want 31415926", id)
				}
				return
			}
		}
		if ready.Err() != nil {
			tail, _ := os.ReadFile(logPath)
			t.Fatalf("fvm-anvil RPC %s did not answer\n%s", endpoint, tail)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func withRPCV1(base string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/rpc/v1") {
		return base
	}
	return base + "/rpc/v1"
}

func deployFWSS(t *testing.T, ctx context.Context, script, rpc, priv, contracts, work string) fwssManifest {
	t.Helper()
	out := filepath.Join(work, "manifest.json")
	dctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(dctx, "python3", script,
		"--rpc-url", rpc,
		"--private-key", priv,
		"--source", contracts,
		"--output", out,
		"--challenge-finality", "2",
		"--max-proving-period", "60",
		"--challenge-window-size", "10",
	)
	cmd.Dir = work
	var stderr bytes.Buffer
	cmd.Stdout = &stderr
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("deploy_fwss.py: %v\n%s", err, stderr.String())
	}
	body, err := os.ReadFile(out)
	require.NoError(t, err)
	var manifest fwssManifest
	require.NoError(t, json.Unmarshal(body, &manifest))
	if manifest.Contracts.PDP == "" || manifest.Contracts.FWSS == "" || manifest.Contracts.Registry == "" || manifest.Contracts.Payments == "" || manifest.Contracts.Token == "" {
		t.Fatalf("deployment manifest is missing contract addresses: %s", body)
	}
	t.Logf("deployed FWSS %s PDP %s registry %s", manifest.Contracts.FWSS, manifest.Contracts.PDP, manifest.Contracts.Registry)
	return manifest
}

func fundFilecoinPay(t *testing.T, ctx context.Context, eth *ethclient.Client, key *ecdsa.PrivateKey, chainID *big.Int, token, payments, fwss, from common.Address, amount *big.Int) {
	t.Helper()
	approve := mustPack(t, "approve", []string{"address", "uint256"}, payments, amount)
	sendAndWait(t, ctx, eth, key, chainID, from, token, big.NewInt(0), approve)
	deposit := mustPack(t, "deposit", []string{"address", "address", "uint256"}, token, from, amount)
	sendAndWait(t, ctx, eth, key, chainID, from, payments, big.NewInt(0), deposit)
	approval := mustPack(t, "setOperatorApproval", []string{"address", "address", "bool", "uint256", "uint256", "uint256"}, token, fwss, true, amount, amount, big.NewInt(31536000))
	sendAndWait(t, ctx, eth, key, chainID, from, payments, big.NewInt(0), approval)
}

func mustPack(t *testing.T, name string, types []string, args ...any) []byte {
	t.Helper()
	inputs := make([]string, len(types))
	for i, typ := range types {
		inputs[i] = fmt.Sprintf(`{"name":"a%d","type":"%s"}`, i, typ)
	}
	raw := fmt.Sprintf(`[{"name":"%s","type":"function","inputs":[%s]}]`, name, strings.Join(inputs, ","))
	parsed, err := abi.JSON(strings.NewReader(raw))
	require.NoError(t, err)
	packed, err := parsed.Pack(name, args...)
	require.NoError(t, err)
	return packed
}

func sendAndWait(t *testing.T, ctx context.Context, eth *ethclient.Client, key *ecdsa.PrivateKey, chainID *big.Int, from, to common.Address, value *big.Int, data []byte) {
	t.Helper()
	nonce, err := eth.PendingNonceAt(ctx, from)
	require.NoError(t, err)
	msg := ethereum.CallMsg{From: from, To: &to, Value: value, Data: data}
	gas, err := eth.EstimateGas(ctx, msg)
	require.NoError(t, err)
	header, err := eth.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	var tx *ethtypes.Transaction
	if header.BaseFee != nil {
		tip := big.NewInt(1)
		feeCap := new(big.Int).Add(new(big.Int).Mul(header.BaseFee, big.NewInt(2)), tip)
		tx = ethtypes.NewTx(&ethtypes.DynamicFeeTx{
			ChainID:   chainID,
			Nonce:     nonce,
			GasTipCap: tip,
			GasFeeCap: feeCap,
			Gas:       gas * 12 / 10,
			To:        &to,
			Value:     value,
			Data:      data,
		})
	} else {
		price, err := eth.SuggestGasPrice(ctx)
		require.NoError(t, err)
		tx = ethtypes.NewTx(&ethtypes.LegacyTx{
			Nonce:    nonce,
			GasPrice: price,
			Gas:      gas * 12 / 10,
			To:       &to,
			Value:    value,
			Data:     data,
		})
	}
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(chainID), key)
	require.NoError(t, err)
	require.NoError(t, eth.SendTransaction(ctx, signed))
	waitReceipt(t, ctx, eth, signed.Hash())
}

func waitReceipt(t *testing.T, ctx context.Context, eth *ethclient.Client, hash common.Hash) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		receipt, err := eth.TransactionReceipt(ctx, hash)
		if err == nil {
			if receipt.Status != ethtypes.ReceiptStatusSuccessful {
				t.Fatalf("transaction %s reverted", hash)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no receipt for %s: %v", hash, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func waitRegistered(t *testing.T, ctx context.Context, eth ethchain.EthClient, provider common.Address) {
	t.Helper()
	registry, err := contract.ServiceRegistryAddress()
	require.NoError(t, err)
	bound, err := contract.NewServiceProviderRegistry(registry, eth)
	require.NoError(t, err)
	deadline := time.Now().Add(2 * time.Minute)
	for {
		ok, err := bound.IsRegisteredProvider(contract.EthCallOpts(ctx), provider)
		require.NoError(t, err)
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("provider registration was not visible on the registry")
		}
		time.Sleep(time.Second)
	}
}

func providerPayee(t *testing.T, ctx context.Context, eth ethchain.EthClient, provider common.Address) common.Address {
	t.Helper()
	registry, err := contract.ServiceRegistryAddress()
	require.NoError(t, err)
	bound, err := contract.NewServiceProviderRegistry(registry, eth)
	require.NoError(t, err)
	id, err := bound.GetProviderIdByAddress(contract.EthCallOpts(ctx), provider)
	require.NoError(t, err)
	payee, err := bound.GetProviderPayee(contract.EthCallOpts(ctx), id)
	require.NoError(t, err)
	if payee == (common.Address{}) {
		t.Fatal("registered provider has no payee")
	}
	return payee
}

func dialFilecoin(t *testing.T, ctx context.Context, httpRPC string) *api.ChainStruct {
	t.Helper()
	ws := "ws" + strings.TrimPrefix(httpRPC, "http")
	var chain api.ChainStruct
	closer, err := jsonrpc.NewMergeClient(ctx, ws, "Filecoin", api.GetInternalStructs(&chain), nil)
	require.NoError(t, err)
	t.Cleanup(closer)
	head, err := chain.ChainHead(ctx)
	require.NoError(t, err)
	if _, err := chain.StateGetRandomnessDigestFromBeacon(ctx, head.Height(), head.Key()); err != nil {
		t.Fatalf("fvm-anvil StateGetRandomnessDigestFromBeacon: %v", err)
	}
	return &chain
}

type noPeers struct{}

func (noPeers) ConnectToPeer(string) (harmonytask.PeerConnection, error) {
	return nil, errors.New("no peers")
}
func (noPeers) SetOnConnect(func(string, harmonytask.PeerConnection)) {}

type staticResources struct{}

func (staticResources) GetResources() (resources.Resources, error) {
	return resources.System(0)
}

type unavailableProofCache struct{}

func (unavailableProofCache) GetPDPLayerIndex(context.Context, cid.Cid) (bool, int, error) {
	return false, 0, nil
}
func (unavailableProofCache) GetPDPLayer(context.Context, cid.Cid, int) ([]indexstore.NodeDigest, error) {
	return nil, errors.New("PDP proof cache is not configured")
}
func (unavailableProofCache) GetPDPNode(context.Context, cid.Cid, int, int64) (bool, *indexstore.NodeDigest, error) {
	return false, nil, errors.New("PDP proof cache is not configured")
}
func (unavailableProofCache) AddPDPLayer(context.Context, cid.Cid, []indexstore.NodeDigest) error {
	return errors.New("PDP proof cache is not configured")
}

func startPDPNode(t *testing.T, ctx context.Context, db *harmonydb.DB, eth ethchain.EthClient, chain *api.ChainStruct, ln net.Listener) pdpHTTP {
	t.Helper()
	root := t.TempDir()
	storageDir := filepath.Join(root, "storage")
	require.NoError(t, os.MkdirAll(storageDir, 0o755))
	meta, err := json.MarshalIndent(&storiface.LocalStorageMeta{
		ID:       storiface.ID(uuid.New().String()),
		Weight:   10,
		CanSeal:  true,
		CanStore: true,
	}, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(storageDir, "sectorstore.json"), meta, 0o644))

	index := paths.NewDBIndex(nil, db)
	localStore, err := paths.NewLocal(ctx, &paths.BasicLocalStorage{PathToJSON: filepath.Join(root, "storage.json")}, index, "")
	require.NoError(t, err)
	require.NoError(t, localStore.OpenPath(ctx, storageDir))
	remote, err := paths.NewRemote(localStore, index, nil, 20, &paths.DefaultPartialFileHandler{})
	require.NoError(t, err)

	drives := []hashfolder.LocalDrive{}
	localPaths, err := localStore.Local(ctx)
	require.NoError(t, err)
	for _, path := range localPaths {
		if !path.CanStore {
			continue
		}
		drives = append(drives, hashfolder.LocalDrive{StorageID: string(path.ID), Root: path.LocalPath})
	}
	hs, err := hashfolder.NewCluster(ctx, db, drives, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hs.Close()) })

	cpr := cachedreader.NewCachedPieceReader(db, pieceprovider.NewSectorReader(remote, index), pieceprovider.NewPieceParkReader(remote, index), nil)
	cpr.SetOpenPieceReader(pieceprovider.NewOpenPieceReader(hs))
	cpr.SetACLPieceReader(pieceprovider.NewACLPieceReader(hs))

	cfg := config.DefaultCurioConfig()
	cfg.HTTP.DenylistServers = config.NewDynamic([]string{})
	deps := &curiodeps.Deps{
		DB:                db,
		Cfg:               cfg,
		CachedPieceReader: cpr,
		LocalStore:        localStore,
		Stor:              remote,
		Si:                index,
		EthClient: lazy.MakeLazy(func() (ethchain.EthClient, error) {
			return eth, nil
		}),
	}

	sched := chainsched.New(chain)
	alerts := curioalerting.NewAlertingSystem(db)
	watcher := pdpv0.NewPDPv0Watcher(db, eth, sched, alerts)
	pdpv0.NewDataSetWatch(watcher)
	pdpv0.NewProvingPeriodWatcher(watcher)
	sender, sendTask := message.NewSenderETH(eth, db)
	prove := pdpv0.NewProveTask(db, eth, chain, watcher, sender, cpr, unavailableProofCache{})
	initPP := pdpv0.NewInitProvingPeriodTask(db, eth, chain, watcher, sender)
	nextPP := pdpv0.NewNextProvingPeriodTask(db, eth, chain, watcher, sender)
	engine, err := harmonytask.New(db, []harmonytask.TaskInterface{sendTask, prove, initPP, nextPP}, "fvm-anvil-pdp:1", noPeers{}, staticResources{})
	require.NoError(t, err)
	_, err = message.NewMessageWatcherEth(db, engine, sched, eth)
	require.NoError(t, err)
	watcher.Run(ctx)
	go sched.Run(ctx)
	t.Cleanup(func() { engine.GracefullyTerminate() })

	mux := chi.NewMux()
	_ = cuhttp.MountRetrievalPublicRoutes(ctx, mux, deps)
	require.NoError(t, pdp.MountRoutes(ctx, mux, pdp.MountDeps{
		DB:         db,
		PieceIO:    piecestore.New(remote, localStore, index),
		EthClient:  eth,
		Chain:      chain,
		EthSender:  sender,
		HashSpaces: hs,
		Local:      localStore,
	}, nil))
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return pdpHTTP{URL: "http://" + ln.Addr().String()}
}

func createDataSet(t *testing.T, ctx context.Context, db *harmonydb.DB, base string, key *ecdsa.PrivateKey, chainID *big.Int, fwss, payer, payee common.Address, clientID int64, read string) int64 {
	t.Helper()
	extra := mustCreateExtra(t, key, chainID, fwss, payer, payee, big.NewInt(clientID), read)
	body, err := json.Marshal(map[string]string{
		"recordKeeper": fwss.Hex(),
		"extraData":    "0x" + hex.EncodeToString(extra),
	})
	require.NoError(t, err)
	res := httpJSON(t, http.MethodPost, base+"/pdp/data-sets", body, http.StatusCreated)
	loc := res.Header.Get("Location")
	require.Contains(t, loc, "/pdp/data-sets/created/")
	txHash := strings.ToLower(loc[strings.LastIndex(loc, "/")+1:])
	require.NoError(t, res.Body.Close())

	wantACL := int32(0)
	if read == pdp.DATASET_READ_RESTRICTED {
		wantACL = 1
	}
	var id int64
	waitUntil(t, ctx, 3*time.Minute, "data set "+read, func() (bool, string) {
		var acl sql.NullInt16
		err := db.QueryRow(ctx, `SELECT id, acl FROM pdp_data_sets WHERE create_message_hash = $1`, txHash).Scan(&id, &acl)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, "row missing for " + txHash
		}
		if err != nil {
			t.Fatalf("reading data set: %v", err)
		}
		if !acl.Valid {
			return false, fmt.Sprintf("id %d acl still null", id)
		}
		if int32(acl.Int16) != wantACL {
			t.Fatalf("data set %d acl %d, want %d", id, acl.Int16, wantACL)
		}
		return true, fmt.Sprintf("id %d acl %d", id, acl.Int16)
	})
	return id
}

func uploadPiece(t *testing.T, base string, piece cid.Cid, raw []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"pieceCid": piece.String()})
	require.NoError(t, err)
	res := httpJSON(t, http.MethodPost, base+"/pdp/piece", body, http.StatusCreated)
	loc := res.Header.Get("Location")
	require.NoError(t, res.Body.Close())
	req, err := http.NewRequest(http.MethodPut, absolute(base, loc), bytes.NewReader(raw))
	require.NoError(t, err)
	put := doHTTP(t, req)
	if put.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT %s: %d %s", loc, put.StatusCode, readBody(t, put))
	}
	require.NoError(t, put.Body.Close())
}

func addPiece(t *testing.T, base string, key *ecdsa.PrivateKey, chainID *big.Int, fwss common.Address, dataSetID, clientID, nonce int64, piece cid.Cid) {
	t.Helper()
	extra := mustAddExtra(t, key, chainID, fwss, big.NewInt(clientID), big.NewInt(nonce), piece.Bytes())
	body, err := json.Marshal(map[string]any{
		"pieces": []map[string]any{{
			"pieceCid": piece.String(),
			"subPieces": []map[string]string{{
				"subPieceCid": piece.String(),
			}},
		}},
		"extraData": "0x" + hex.EncodeToString(extra),
	})
	require.NoError(t, err)
	res := httpJSON(t, http.MethodPost, fmt.Sprintf("%s/pdp/data-sets/%d/pieces", base, dataSetID), body, http.StatusCreated)
	require.NoError(t, res.Body.Close())
}

func assertPublicDownload(t *testing.T, base string, piece cid.Cid, raw []byte) {
	t.Helper()
	res := doHTTP(t, mustReq(t, http.MethodGet, base+"/public/"+piece.String()))
	body := readBody(t, res)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Equal(t, raw, body)
}

func assertPrivateHidden(t *testing.T, base string, v1, v2 cid.Cid) {
	t.Helper()
	for _, piece := range []cid.Cid{v1, v2} {
		res := doHTTP(t, mustReq(t, http.MethodGet, base+"/public/"+piece.String()))
		body := readBody(t, res)
		require.NoError(t, res.Body.Close())
		require.Equalf(t, http.StatusNotFound, res.StatusCode, "public %s: %s", piece, body)
	}
	res := doHTTP(t, mustReq(t, http.MethodGet, base+"/download/"+v2.String()))
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusUnauthorized, res.StatusCode)
	require.Equal(t, "FOC-Grant", res.Header.Get("WWW-Authenticate"))
}

func assertPrivateDownload(t *testing.T, base string, owner *ecdsa.PrivateKey, piece cid.Cid, raw []byte, chainID *big.Int) {
	t.Helper()
	presentation, err := keysmith.IssueOwnerPresentation(owner, privateGroupKey, privateGroupCommitment, piece.Bytes(), chainID, time.Now())
	require.NoError(t, err)
	req := mustReq(t, http.MethodGet, base+"/download/"+piece.String())
	req.Header.Set("Authorization", "FOC-Grant "+b64(presentation))
	res := doHTTP(t, req)
	body := readBody(t, res)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Equal(t, raw, body)
}

func waitPiecesReady(t *testing.T, ctx context.Context, db *harmonydb.DB, chain *api.ChainStruct, ids ...int64) {
	t.Helper()
	waitUntil(t, ctx, 4*time.Minute, "pieces ready to prove", func() (bool, string) {
		var waiting []string
		for _, id := range ids {
			var ready bool
			var pieces int
			err := db.QueryRow(ctx, `
				SELECT init_ready,
				       (SELECT COUNT(*) FROM pdp_data_set_pieces WHERE data_set = $1 AND piece_id IS NOT NULL)
				FROM pdp_data_sets WHERE id = $1`, id).Scan(&ready, &pieces)
			if err != nil {
				t.Fatalf("data set %d: %v", id, err)
			}
			if !ready || pieces < 1 {
				waiting = append(waiting, fmt.Sprintf("%d ready=%v pieces=%d", id, ready, pieces))
			}
		}
		height := chainHeight(ctx, chain)
		if len(waiting) > 0 {
			return false, fmt.Sprintf("height %d %s", height, strings.Join(waiting, "; "))
		}
		return true, fmt.Sprintf("height %d", height)
	})
}

func waitProved(t *testing.T, ctx context.Context, db *harmonydb.DB, eth ethchain.EthClient, chain *api.ChainStruct) {
	t.Helper()
	waitUntil(t, ctx, 8*time.Minute, "two proved data sets", func() (bool, string) {
		var rows []struct {
			Hash    *string `db:"signed_hash"`
			Success *bool   `db:"send_success"`
			Err     *string `db:"send_error"`
		}
		err := db.Select(ctx, &rows, `SELECT signed_hash, send_success, send_error FROM message_sends_eth WHERE send_reason = 'pdp-prove'`)
		if err != nil {
			t.Fatalf("prove sends: %v", err)
		}
		ok := 0
		var notes []string
		for _, row := range rows {
			hash, success, sendErr := "", false, ""
			if row.Hash != nil {
				hash = *row.Hash
			}
			if row.Success != nil {
				success = *row.Success
			}
			if row.Err != nil {
				sendErr = *row.Err
			}
			if !success {
				notes = append(notes, fmt.Sprintf("pending %s %s", hash, sendErr))
				continue
			}
			receipt, err := eth.TransactionReceipt(ctx, common.HexToHash(hash))
			if err != nil {
				notes = append(notes, hash+" receipt pending")
				continue
			}
			if receipt.Status != ethtypes.ReceiptStatusSuccessful {
				t.Fatalf("pdp-prove %s reverted", hash)
			}
			ok++
		}
		detail := fmt.Sprintf("height %d proved %d %s", chainHeight(ctx, chain), ok, strings.Join(notes, "; "))
		return ok >= 2, detail
	})
}

func chainHeight(ctx context.Context, chain *api.ChainStruct) int64 {
	head, err := chain.ChainHead(ctx)
	if err != nil || head == nil {
		return -1
	}
	return int64(head.Height())
}

func waitUntil(t *testing.T, ctx context.Context, d time.Duration, what string, fn func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(d)
	last := ""
	for {
		ok, detail := fn()
		last = detail
		if ok {
			t.Logf("%s: %s", what, detail)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %s", what, last)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

func mustCreateExtra(t *testing.T, key *ecdsa.PrivateKey, chainID *big.Int, fwss, payer, payee common.Address, clientID *big.Int, read string) []byte {
	t.Helper()
	sig := signFWSS(t, key, "CreateDataSet", createTypes(), fwssDomain(chainID, fwss), apitypes.TypedDataMessage{
		"clientDataSetId": clientID.String(),
		"payee":           payee.Hex(),
		"metadata":        []any{map[string]any{"key": "read", "value": read}},
	})
	args, err := createArgs()
	require.NoError(t, err)
	packed, err := args.Pack(payer, clientID, []string{"read"}, []string{read}, sig)
	require.NoError(t, err)
	return packed
}

func mustAddExtra(t *testing.T, key *ecdsa.PrivateKey, chainID *big.Int, fwss common.Address, clientID, nonce *big.Int, piece []byte) []byte {
	t.Helper()
	sig := signFWSS(t, key, "AddPieces", addTypes(), fwssDomain(chainID, fwss), apitypes.TypedDataMessage{
		"clientDataSetId": clientID.String(),
		"nonce":           nonce.String(),
		"pieceData":       []any{map[string]any{"data": "0x" + hex.EncodeToString(piece)}},
		"pieceMetadata":   []any{},
	})
	args, err := addArgs()
	require.NoError(t, err)
	packed, err := args.Pack(nonce, [][]string{}, [][]string{}, sig)
	require.NoError(t, err)
	return packed
}

func fwssDomain(chainID *big.Int, fwss common.Address) apitypes.TypedDataDomain {
	return apitypes.TypedDataDomain{
		Name:              "FilecoinWarmStorageService",
		Version:           "1",
		ChainId:           (*gethmath.HexOrDecimal256)(chainID),
		VerifyingContract: fwss.Hex(),
	}
}

func createTypes() apitypes.Types {
	return apitypes.Types{
		"EIP712Domain": {
			{Name: "name", Type: "string"},
			{Name: "version", Type: "string"},
			{Name: "chainId", Type: "uint256"},
			{Name: "verifyingContract", Type: "address"},
		},
		"MetadataEntry": {
			{Name: "key", Type: "string"},
			{Name: "value", Type: "string"},
		},
		"CreateDataSet": {
			{Name: "clientDataSetId", Type: "uint256"},
			{Name: "payee", Type: "address"},
			{Name: "metadata", Type: "MetadataEntry[]"},
		},
	}
}

func addTypes() apitypes.Types {
	return apitypes.Types{
		"EIP712Domain": createTypes()["EIP712Domain"],
		"MetadataEntry": {
			{Name: "key", Type: "string"},
			{Name: "value", Type: "string"},
		},
		"Cid": {{Name: "data", Type: "bytes"}},
		"PieceMetadata": {
			{Name: "pieceIndex", Type: "uint256"},
			{Name: "metadata", Type: "MetadataEntry[]"},
		},
		"AddPieces": {
			{Name: "clientDataSetId", Type: "uint256"},
			{Name: "nonce", Type: "uint256"},
			{Name: "pieceData", Type: "Cid[]"},
			{Name: "pieceMetadata", Type: "PieceMetadata[]"},
		},
	}
}

func signFWSS(t *testing.T, key *ecdsa.PrivateKey, primary string, types apitypes.Types, domain apitypes.TypedDataDomain, message apitypes.TypedDataMessage) []byte {
	t.Helper()
	digest, _, err := apitypes.TypedDataAndHash(apitypes.TypedData{
		Types:       types,
		PrimaryType: primary,
		Domain:      domain,
		Message:     message,
	})
	require.NoError(t, err)
	sig, err := crypto.Sign(digest, key)
	require.NoError(t, err)
	sig[64] += 27
	s := new(big.Int).SetBytes(sig[32:64])
	half := new(big.Int).Rsh(crypto.S256().Params().N, 1)
	if s.Cmp(half) > 0 {
		s.Sub(crypto.S256().Params().N, s)
		if sig[64] == 27 {
			sig[64] = 28
		} else {
			sig[64] = 27
		}
		var out [32]byte
		sb := s.Bytes()
		copy(out[32-len(sb):], sb)
		copy(sig[32:64], out[:])
	}
	return sig
}

func createArgs() (abi.Arguments, error) {
	addressType, err := abi.NewType("address", "", nil)
	if err != nil {
		return nil, err
	}
	uintType, err := abi.NewType("uint256", "", nil)
	if err != nil {
		return nil, err
	}
	stringArray, err := abi.NewType("string[]", "", nil)
	if err != nil {
		return nil, err
	}
	bytesType, err := abi.NewType("bytes", "", nil)
	if err != nil {
		return nil, err
	}
	return abi.Arguments{
		{Type: addressType},
		{Type: uintType},
		{Type: stringArray},
		{Type: stringArray},
		{Type: bytesType},
	}, nil
}

func addArgs() (abi.Arguments, error) {
	uintType, err := abi.NewType("uint256", "", nil)
	if err != nil {
		return nil, err
	}
	matrix, err := abi.NewType("string[][]", "", nil)
	if err != nil {
		return nil, err
	}
	bytesType, err := abi.NewType("bytes", "", nil)
	if err != nil {
		return nil, err
	}
	return abi.Arguments{{Type: uintType}, {Type: matrix}, {Type: matrix}, {Type: bytesType}}, nil
}

func pieceCIDs(t *testing.T, raw []byte) (cid.Cid, cid.Cid) {
	t.Helper()
	cp := &commp.Calc{}
	_, err := cp.Write(raw)
	require.NoError(t, err)
	digest, _, err := cp.Digest()
	require.NoError(t, err)
	v1, err := commcid.DataCommitmentV1ToCID(digest)
	require.NoError(t, err)
	v2, err := commcid.DataCommitmentToPieceCidv2(digest, uint64(len(raw)))
	require.NoError(t, err)
	return v1, v2
}

func feeCAR(t *testing.T, owner common.Address) []byte {
	t.Helper()
	salt := bytes.Repeat([]byte{0x33}, 16)
	meta := map[string]any{
		"foc/v":    uint64(2),
		"foc/own":  owner.Hex(),
		"foc/gkid": "0x" + hex.EncodeToString(privateGroupKey),
		"foc/salt": "0x" + hex.EncodeToString(salt),
	}
	protected, err := cbor.Marshal(map[int64]any{
		1:      int64(-65793),
		16:     "application/vnd.filecoin-encryption+cose",
		5:      []byte{1, 2, 3, 4, 5, 6, 7},
		-1:     uint64(262144),
		-65792: meta,
	})
	require.NoError(t, err)
	body, err := cbor.Marshal([]any{protected, map[int64]any{}, nil})
	require.NoError(t, err)
	tagged, err := cbor.Marshal(cbor.RawTag{Number: 16, Content: body})
	require.NoError(t, err)
	payload := append(tagged, []byte("ciphertext")...)
	return fileRootCAR(t, payload)
}

func fileRootCAR(t *testing.T, payload []byte) []byte {
	t.Helper()
	sum, err := mh.Sum(payload, mh.SHA2_256, -1)
	require.NoError(t, err)
	leaf := cid.NewCidV1(cid.Raw, sum)
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(uint64(len(payload)))
	fsBytes, err := fsn.GetBytes()
	require.NoError(t, err)
	nd := new(merkledag.ProtoNode)
	require.NoError(t, nd.SetCidBuilder(merkledag.V1CidPrefix()))
	nd.SetData(fsBytes)
	require.NoError(t, nd.AddRawLink("", &ipldformat.Link{Name: "", Size: uint64(len(payload)), Cid: leaf}))

	var buf bytes.Buffer
	require.NoError(t, car.WriteHeader(&car.CarHeader{Roots: []cid.Cid{nd.Cid()}, Version: 1}, &buf))
	require.NoError(t, util.LdWrite(&buf, nd.Cid().Bytes(), nd.RawData()))
	require.NoError(t, util.LdWrite(&buf, leaf.Bytes(), payload))
	return buf.Bytes()
}

var httpClient = &http.Client{Timeout: 3 * time.Minute}

func httpJSON(t *testing.T, method, url string, body []byte, want int) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res := doHTTP(t, req)
	if res.StatusCode != want {
		t.Fatalf("%s %s: %d %s", method, url, res.StatusCode, readBody(t, res))
	}
	return res
}

func mustReq(t *testing.T, method, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	require.NoError(t, err)
	return req
}

func doHTTP(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	res, err := httpClient.Do(req)
	require.NoError(t, err)
	return res
}

func readBody(t *testing.T, res *http.Response) []byte {
	t.Helper()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return body
}

func absolute(base, loc string) string {
	if strings.HasPrefix(loc, "http://") || strings.HasPrefix(loc, "https://") {
		return loc
	}
	return base + loc
}

func b64(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

var (
	privateGroupKey        = bytes.Repeat([]byte{0x11}, 16)
	privateGroupCommitment = bytes.Repeat([]byte{0x22}, 16)
)
