package message

import (
	"context"
	"database/sql"
	"errors"
	"math/big"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

type mockEthReorgClient struct {
	receipt      *types.Receipt
	receiptErr   error
	tx           *types.Transaction
	pending      bool
	txErr        error
	sendErr      error
	sendCalls    atomic.Int32
	lastSentHash common.Hash
}

func (m *mockEthReorgClient) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	if m.receiptErr != nil {
		return nil, m.receiptErr
	}
	return m.receipt, nil
}

func (m *mockEthReorgClient) TransactionByHash(context.Context, common.Hash) (*types.Transaction, bool, error) {
	if m.txErr != nil {
		return nil, false, m.txErr
	}
	return m.tx, m.pending, nil
}

func (m *mockEthReorgClient) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return &types.Header{Number: big.NewInt(100)}, nil
}

func (m *mockEthReorgClient) SendTransaction(_ context.Context, tx *types.Transaction) error {
	m.sendCalls.Add(1)
	m.lastSentHash = tx.Hash()
	return m.sendErr
}

func mustSignedEthTxBytes(t *testing.T) ([]byte, common.Hash) {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	signer := types.LatestSignerForChainID(big.NewInt(314159))
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   big.NewInt(314159),
		Nonce:     7,
		GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(2),
		Gas:       21000,
		To:        &common.Address{},
		Value:     big.NewInt(0),
		Data:      []byte{0x01},
	})
	signed, err := types.SignTx(tx, signer, key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw, signed.Hash()
}

func TestIsAlreadyKnownEthSend(t *testing.T) {
	require.True(t, isAlreadyKnownEthSend(nil))
	require.True(t, isAlreadyKnownEthSend(errors.New("already known")))
	require.True(t, isAlreadyKnownEthSend(errors.New("message with nonce already exists")))
	require.False(t, isAlreadyKnownEthSend(errors.New("nonce too low")))
}

func TestIsFeeBumpOwnedEthSend(t *testing.T) {
	require.False(t, isFeeBumpOwnedEthSend(nil))
	require.True(t, isFeeBumpOwnedEthSend(errors.New("replacement transaction underpriced")))
	require.True(t, isFeeBumpOwnedEthSend(errors.New("replace by fee has too low gaspremium")))
	require.False(t, isFeeBumpOwnedEthSend(errors.New("nonce too low")))
}

func TestIsNonceConsumedEthSend(t *testing.T) {
	require.False(t, isNonceConsumedEthSend(nil))
	require.True(t, isNonceConsumedEthSend(errors.New("nonce too low")))
	require.True(t, isNonceConsumedEthSend(errors.New("nonce has already been used")))
	require.False(t, isNonceConsumedEthSend(errors.New("replacement transaction underpriced")))
}

func TestCheckEthReorgCandidate_receiptPresentNoSend(t *testing.T) {
	raw, hash := mustSignedEthTxBytes(t)
	eth := &mockEthReorgClient{
		receipt: &types.Receipt{BlockNumber: big.NewInt(100), TxHash: hash},
	}
	var reincluded int
	mw := &MessageWatcherEth{
		api:            eth,
		ethCallTimeout: defaultEthCallTimeout,
		afterEthReincludeFn: func(_ context.Context, _ ethReorgCandidate, _ *types.Receipt) error {
			reincluded++
			return nil
		},
	}
	err := mw.checkEthReorgCandidate(context.Background(), ethReorgCandidate{
		WaitHash:     hash.Hex(),
		ChainHash:    hash.Hex(),
		SignedTx:     raw,
		ConfirmEpoch: sql.NullInt64{Int64: 100, Valid: true},
		TxStatus:     "confirmed",
	})
	require.NoError(t, err)
	require.Equal(t, 1, reincluded)
	require.Equal(t, int32(0), eth.sendCalls.Load())
}

func TestCheckEthReorgCandidate_pendingInMempoolNoSend(t *testing.T) {
	raw, hash := mustSignedEthTxBytes(t)
	eth := &mockEthReorgClient{
		receiptErr: ethereum.NotFound,
		tx:         types.NewTransaction(0, common.Address{}, big.NewInt(0), 0, big.NewInt(0), nil),
		pending:    true,
	}
	mw := &MessageWatcherEth{api: eth, ethCallTimeout: defaultEthCallTimeout}
	err := mw.checkEthReorgCandidate(context.Background(), ethReorgCandidate{
		WaitHash:  hash.Hex(),
		ChainHash: hash.Hex(),
		SignedTx:  raw,
		TxStatus:  "pending",
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), eth.sendCalls.Load())
}

func TestCheckEthReorgCandidate_republishWhenDropped(t *testing.T) {
	raw, hash := mustSignedEthTxBytes(t)
	eth := &mockEthReorgClient{
		receiptErr: ethereum.NotFound,
		txErr:      ethereum.NotFound,
	}
	var republished int
	mw := &MessageWatcherEth{
		api:            eth,
		ethCallTimeout: defaultEthCallTimeout,
		afterEthRepublishFn: func(context.Context, ethReorgCandidate) error {
			republished++
			return nil
		},
	}
	err := mw.checkEthReorgCandidate(context.Background(), ethReorgCandidate{
		WaitHash:   hash.Hex(),
		ChainHash:  hash.Hex(),
		SignedTx:   raw,
		SendReason: "pdp-addpieces",
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), eth.sendCalls.Load())
	require.Equal(t, hash, eth.lastSentHash)
	require.Equal(t, 1, republished)
}

func TestCheckEthReorgCandidate_alreadyKnownCountsAsRepublish(t *testing.T) {
	raw, hash := mustSignedEthTxBytes(t)
	eth := &mockEthReorgClient{
		receiptErr: ethereum.NotFound,
		txErr:      ethereum.NotFound,
		sendErr:    errors.New("already known"),
	}
	var republished int
	mw := &MessageWatcherEth{
		api:            eth,
		ethCallTimeout: defaultEthCallTimeout,
		afterEthRepublishFn: func(context.Context, ethReorgCandidate) error {
			republished++
			return nil
		},
	}
	err := mw.checkEthReorgCandidate(context.Background(), ethReorgCandidate{
		WaitHash:  hash.Hex(),
		ChainHash: hash.Hex(),
		SignedTx:  raw,
	})
	require.NoError(t, err)
	require.Equal(t, 1, republished)
}

func TestCheckEthReorgCandidate_underpricedLeftToFeeReplacer(t *testing.T) {
	raw, hash := mustSignedEthTxBytes(t)
	eth := &mockEthReorgClient{
		receiptErr: ethereum.NotFound,
		txErr:      ethereum.NotFound,
		sendErr:    errors.New("replacement transaction underpriced"),
	}
	mw := &MessageWatcherEth{
		api:            eth,
		ethCallTimeout: defaultEthCallTimeout,
		afterEthNonceLostFn: func(context.Context, ethReorgCandidate) error {
			t.Fatal("underpriced must not trigger nonce-lost recovery")
			return nil
		},
		afterEthRepublishFn: func(context.Context, ethReorgCandidate) error {
			t.Fatal("underpriced must not count as republish success")
			return nil
		},
	}
	err := mw.checkEthReorgCandidate(context.Background(), ethReorgCandidate{
		WaitHash:  hash.Hex(),
		ChainHash: hash.Hex(),
		SignedTx:  raw,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), eth.sendCalls.Load())
}

func TestCheckEthReorgCandidate_nonceConsumedNotifiesHook(t *testing.T) {
	raw, hash := mustSignedEthTxBytes(t)
	eth := &mockEthReorgClient{
		receiptErr: ethereum.NotFound,
		txErr:      ethereum.NotFound,
		sendErr:    errors.New("nonce too low"),
	}
	var lost int
	mw := &MessageWatcherEth{
		api:            eth,
		ethCallTimeout: defaultEthCallTimeout,
		afterEthNonceLostFn: func(_ context.Context, c ethReorgCandidate) error {
			require.Equal(t, "pdp-addpieces", c.SendReason)
			lost++
			return nil
		},
	}
	err := mw.checkEthReorgCandidate(context.Background(), ethReorgCandidate{
		WaitHash:   hash.Hex(),
		ChainHash:  hash.Hex(),
		SignedTx:   raw,
		SendReason: "pdp-addpieces",
	})
	require.NoError(t, err)
	require.Equal(t, 1, lost)
}
