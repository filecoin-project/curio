package keysmith

import (
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

const (
	ownerGrantLifetime   = int64(7 * 24 * 3600)
	ownerRequestLifetime = int64(120)
)

// IssueOwnerPresentation returns a one-link FOC-Grant the piece owner can present
// to download pieceCID. The link node is groupKey, the bearer is the owner, and
// the link key commitment equals groupKeyCommitment. chainID is the Ethereum
// chain id the provider compares. now is the clock both expiries are taken from.
// The request is valid for 120 seconds. groupKey and groupKeyCommitment are 16 bytes.
// pieceCID is the binary CID in the download URL.
func IssueOwnerPresentation(ownerKey *ecdsa.PrivateKey, groupKey, groupKeyCommitment, pieceCID []byte, chainID *big.Int, now time.Time) ([]byte, error) {
	if ownerKey == nil {
		return nil, fmt.Errorf("owner key is required")
	}
	if len(groupKey) != 16 || len(groupKeyCommitment) != 16 {
		return nil, fmt.Errorf("group key and commitment must be 16 bytes")
	}
	if len(pieceCID) == 0 {
		return nil, fmt.Errorf("piece CID is required")
	}
	if chainID == nil || chainID.Sign() <= 0 || !chainID.IsUint64() || chainID.Cmp(big.NewInt(maxSafeInteger)) > 0 {
		return nil, fmt.Errorf("chain id must be a positive integer at most 2^53-1")
	}

	owner := crypto.PubkeyToAddress(ownerKey.PublicKey)
	linkExpires := now.Unix() + ownerGrantLifetime
	if linkExpires <= 0 || linkExpires > maxSafeInteger {
		return nil, fmt.Errorf("grant expiry is outside the canonical integer range")
	}
	reqExpires := now.Unix() + ownerRequestLifetime
	grant := grantChain{
		owner:              owner,
		groupKey:           append([]byte(nil), groupKey...),
		blockChain:         new(big.Int).Set(chainID),
		groupKeyCommitment: append([]byte(nil), groupKeyCommitment...),
		links: []claimLink{{
			node:          NODE_GROUP_KEY,
			bearer:        owner,
			maxDepth:      0,
			keyCommitment: append([]byte(nil), groupKeyCommitment...),
			expires:       linkExpires,
		}},
	}
	linkSig, err := signEIP712(ownerKey, "ReadGrant", readGrantMessage(grant, grant.links[0]))
	if err != nil {
		return nil, err
	}
	grant.links[0].signature = linkSig
	reqSig, err := signEIP712(ownerKey, "ReadRequest", readRequestMessage(grant.blockChain, pieceCID, reqExpires))
	if err != nil {
		return nil, err
	}
	return encodeOwnerPresentation(grant, readRequest{pieceCID: pieceCID, expires: reqExpires, signature: reqSig})
}

// signEIP712 signs an EIP-712 struct in the low-s form Keysmith accepts.
// The caller has already built msg for primary.
func signEIP712(key *ecdsa.PrivateKey, primary string, msg any) ([]byte, error) {
	sum, err := hashTyped(primary, msg)
	if err != nil {
		return nil, err
	}
	raw, err := crypto.Sign(sum, key)
	if err != nil {
		return nil, err
	}
	sig, err := normalSignature(raw)
	if err != nil {
		return nil, err
	}
	if len(sig) != 65 {
		return nil, fmt.Errorf("owner signature is not low-s")
	}
	return sig, nil
}

// encodeOwnerPresentation is the canonical CBOR of a one-link owner presentation.
// The caller has signed the link and the request.
func encodeOwnerPresentation(grant grantChain, req readRequest) ([]byte, error) {
	if len(grant.links) != 1 {
		return nil, fmt.Errorf("an owner presentation has one link")
	}
	link := grant.links[0]
	linkMap := map[int64]any{
		0:  uint64(FOC_VERSION),
		1:  link.node,
		2:  grant.owner.Bytes(),
		3:  grant.groupKey,
		4:  link.bearer.Bytes(),
		5:  uint64(link.maxDepth),
		6:  grant.blockChain.Uint64(),
		7:  link.keyCommitment,
		8:  link.signature,
		10: grant.groupKeyCommitment,
		11: uint64(link.expires),
	}
	reqMap := map[int64]any{
		0: req.pieceCID,
		1: uint64(req.expires),
		2: req.signature,
	}
	raw, err := presEnc.Marshal([]any{uint64(FOC_VERSION), []any{linkMap}, reqMap})
	if err != nil {
		return nil, fmt.Errorf("encoding presentation: %w", err)
	}
	return raw, nil
}
