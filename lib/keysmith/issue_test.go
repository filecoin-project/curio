package keysmith

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestIssueOwnerPresentation(t *testing.T) {
	ownerKey := testKey(t, "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80")
	groupKey := common.Hex2Bytes("00112233445566778899aabbccddeeff")
	commitment := bytes16(0x11)
	piece := []byte{0x01, 0x55, 0x91, 0x20, 0x24}
	chainID := new(big.Int).SetUint64(31415926)
	now := testNowTime()

	raw, err := IssueOwnerPresentation(ownerKey, groupKey, commitment, piece, chainID, now)
	require.NoError(t, err)

	labels := PieceLabels{
		Owner:    crypto.PubkeyToAddress(ownerKey.PublicKey).Hex(),
		GroupKey: "0x" + common.Bytes2Hex(groupKey),
		Salt:     "0x000102030405060708090a0b0c0d0e0f",
	}
	_, err = VerifyPresentation(raw, piece, labels, chainID, now)
	require.NoError(t, err)

	_, err = VerifyPresentation(raw, []byte{0x01}, labels, chainID, now)
	require.Error(t, err)

	_, err = IssueOwnerPresentation(ownerKey, groupKey[:15], commitment, piece, chainID, now)
	require.Error(t, err)
	_, err = IssueOwnerPresentation(nil, groupKey, commitment, piece, chainID, time.Unix(testNow, 0))
	require.Error(t, err)
}
