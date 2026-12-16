package webrpc

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/deps"
	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/pdp"
)

const pdpMSPTestPiece = "bafkzcibcaablqfyjsvd3rrmqmd7n4f7i73ybzuxfq4p4za6lft2jeaaaaguxefq"

type pdpMSPTestKey struct {
	kid  string
	priv ed25519.PrivateKey
	jwk  string
}

func newPDPMSPTestKey(t *testing.T, kid string) pdpMSPTestKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return pdpMSPTestKey{priv: priv}.withKID(t, kid)
}

func (k pdpMSPTestKey) withKID(t *testing.T, kid string) pdpMSPTestKey {
	t.Helper()
	jwk, err := json.Marshal(map[string]string{
		"kty": "OKP", "crv": "Ed25519", "kid": kid,
		"x": base64.RawURLEncoding.EncodeToString(k.priv.Public().(ed25519.PublicKey)),
	})
	require.NoError(t, err)
	return pdpMSPTestKey{kid: kid, priv: k.priv, jwk: string(jwk)}
}

func (k pdpMSPTestKey) request(t *testing.T, issuer, audience string) *http.Request {
	t.Helper()
	header, err := json.Marshal(map[string]string{"alg": pdp.MSP_ALG_EDDSA, "typ": "JWT", "kid": k.kid})
	require.NoError(t, err)
	claims, err := json.Marshal(map[string]any{
		"iss":      issuer,
		"aud":      audience,
		"exp":      time.Now().Add(time.Minute).Unix(),
		"op":       pdp.MSP_OP_WITNESS_READ,
		"pieceCid": pdpMSPTestPiece,
	})
	require.NoError(t, err)
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	token := unsigned + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(k.priv, []byte(unsigned)))

	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func TestIntegration_PDPMSPOperatorFlow(t *testing.T) {
	t.Setenv("DEV_CURIO_EXTERNAL_URL", "https://sp.example.com/")

	ctx := context.Background()
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	rpc := &WebRPC{Deps: &deps.Deps{DB: db, Cfg: config.DefaultCurioConfig()}}

	const issuer = "https://msp.example"

	list, err := rpc.PDPMSPList(ctx)
	require.NoError(t, err)
	require.Equal(t, "https://sp.example.com", list.Audience)
	require.Equal(t, []PDPMSP{}, list.MSPs)
	verifier := pdp.NewMSPVerifier(db, list.Audience)
	refused := func(k pdpMSPTestKey) error {
		_, err := verifier.VerifyWitness(k.request(t, issuer, list.Audience), pdpMSPTestPiece)
		return err
	}
	accepted := func(k pdpMSPTestKey) pdp.MSPGrant {
		grant, err := verifier.VerifyWitness(k.request(t, issuer, list.Audience), pdpMSPTestPiece)
		require.NoError(t, err)
		return grant
	}

	require.ErrorContains(t, rpc.PDPMSPAdd(ctx, "   ", true, false), "cannot be empty")
	require.NoError(t, rpc.PDPMSPAdd(ctx, "  "+issuer+" ", true, false))
	require.ErrorContains(t, rpc.PDPMSPAdd(ctx, issuer, true, false), "already exists")

	list, err = rpc.PDPMSPList(ctx)
	require.NoError(t, err)
	require.Len(t, list.MSPs, 1)
	msp := list.MSPs[0]
	require.Equal(t, issuer, msp.Issuer)
	require.True(t, msp.Enabled)
	require.True(t, msp.WitnessRead)
	require.False(t, msp.WitnessRestrictedPieces)
	require.Equal(t, []PDPMSPKey{}, msp.Keys)

	oldKey := newPDPMSPTestKey(t, "key-old")
	require.ErrorIs(t, refused(oldKey), pdp.ErrMSPUnauthenticated)
	const invalidJWK = `{"kty":"OKP","crv":"Ed25519","kid":"key-old","x":"7________________________________________38"}`
	require.EqualError(t, rpc.PDPMSPAddKey(ctx, msp.ID, invalidJWK), "invalid Ed25519 public key")
	require.NoError(t, rpc.PDPMSPAddKey(ctx, msp.ID, oldKey.jwk))
	require.Equal(t, pdp.MSPGrant{MSPID: msp.ID, Issuer: issuer, RestrictedPieces: false}, accepted(oldKey))

	require.ErrorContains(t, rpc.PDPMSPAddKey(ctx, msp.ID, oldKey.jwk), "key ID cannot be registered twice")
	require.ErrorContains(t, rpc.PDPMSPAddKey(ctx, msp.ID+1000, newPDPMSPTestKey(t, "key-x").jwk), "MSP not found")
	private, err := json.Marshal(map[string]string{
		"kty": "OKP", "crv": "Ed25519", "kid": "key-private",
		"x": base64.RawURLEncoding.EncodeToString(oldKey.priv.Public().(ed25519.PublicKey)),
		"d": base64.RawURLEncoding.EncodeToString(oldKey.priv.Seed()),
	})
	require.NoError(t, err)
	require.ErrorContains(t, rpc.PDPMSPAddKey(ctx, msp.ID, string(private)), "private key")

	newKey := newPDPMSPTestKey(t, "key-new")
	require.NoError(t, rpc.PDPMSPAddKey(ctx, msp.ID, newKey.jwk))
	accepted(oldKey)
	accepted(newKey)

	list, err = rpc.PDPMSPList(ctx)
	require.NoError(t, err)
	require.Len(t, list.MSPs[0].Keys, 2)
	require.Equal(t, "key-old", list.MSPs[0].Keys[0].KID)
	encoded, err := json.Marshal(list.MSPs[0].Keys[0])
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.Equal(t, oldKey.kid, fields["kid"])
	require.NotContains(t, fields, "key_id")
	require.NotContains(t, fields, "msp_id")

	require.NoError(t, rpc.PDPMSPRevokeKey(ctx, list.MSPs[0].Keys[0].ID))
	require.ErrorContains(t, rpc.PDPMSPRevokeKey(ctx, list.MSPs[0].Keys[0].ID), "already revoked")
	require.ErrorIs(t, refused(oldKey), pdp.ErrMSPUnauthenticated)
	accepted(newKey)
	require.ErrorContains(t, rpc.PDPMSPAddKey(ctx, msp.ID, oldKey.jwk), "key ID cannot be registered twice")
	replacement := newPDPMSPTestKey(t, oldKey.kid)
	require.ErrorContains(t, rpc.PDPMSPAddKey(ctx, msp.ID, replacement.jwk), "key ID cannot be registered twice")
	relabelled := oldKey.withKID(t, "key-old-again")
	require.ErrorContains(t, rpc.PDPMSPAddKey(ctx, msp.ID, relabelled.jwk), "public key cannot be registered twice")
	require.ErrorIs(t, refused(relabelled), pdp.ErrMSPUnauthenticated)

	require.NoError(t, rpc.PDPMSPAdd(ctx, "https://other.example", false, true))
	list, err = rpc.PDPMSPList(ctx)
	require.NoError(t, err)
	require.Len(t, list.MSPs, 2)
	require.Equal(t, "https://other.example", list.MSPs[1].Issuer)
	require.False(t, list.MSPs[1].WitnessRead)
	require.False(t, list.MSPs[1].WitnessRestrictedPieces)
	require.NoError(t, rpc.PDPMSPAddKey(ctx, list.MSPs[1].ID, newKey.jwk))

	_, err = db.Exec(ctx, `UPDATE pdp_msp_keys SET created_at = $2 WHERE msp_id = $1`, msp.ID, msp.CreatedAt)
	require.NoError(t, err)
	list, err = rpc.PDPMSPList(ctx)
	require.NoError(t, err)
	require.Len(t, list.MSPs, 2)
	require.Equal(t, msp.ID, list.MSPs[0].ID)
	keys, otherKeys := list.MSPs[0].Keys, list.MSPs[1].Keys
	require.Len(t, keys, 2)
	require.Equal(t, keys[0].CreatedAt, keys[1].CreatedAt)
	require.Less(t, keys[0].ID, keys[1].ID)
	require.NotNil(t, keys[0].RevokedAt)
	require.Nil(t, keys[1].RevokedAt)
	require.Equal(t, msp.ID, keys[1].MSPID)
	require.Equal(t, newKey.kid, keys[1].KID)
	require.Len(t, otherKeys, 1)
	require.Equal(t, list.MSPs[1].ID, otherKeys[0].MSPID)
	require.Equal(t, newKey.kid, otherKeys[0].KID)
	require.NotEqual(t, keys[1].ID, otherKeys[0].ID)

	require.NoError(t, rpc.PDPMSPSetPermissions(ctx, msp.ID, true, true))
	require.True(t, accepted(newKey).RestrictedPieces)
	require.NoError(t, rpc.PDPMSPSetPermissions(ctx, msp.ID, false, true))
	list, err = rpc.PDPMSPList(ctx)
	require.NoError(t, err)
	require.Equal(t, msp.ID, list.MSPs[0].ID)
	require.False(t, list.MSPs[0].WitnessRead)
	require.False(t, list.MSPs[0].WitnessRestrictedPieces)
	require.ErrorIs(t, refused(newKey), pdp.ErrMSPForbidden)
	require.NoError(t, rpc.PDPMSPSetPermissions(ctx, msp.ID, true, false))
	require.False(t, accepted(newKey).RestrictedPieces)
	require.ErrorContains(t, rpc.PDPMSPSetPermissions(ctx, msp.ID+1000, true, true), "MSP not found")

	require.NoError(t, rpc.PDPMSPSetEnabled(ctx, msp.ID, false))
	require.ErrorIs(t, refused(newKey), pdp.ErrMSPUnauthenticated)
	require.NoError(t, rpc.PDPMSPSetEnabled(ctx, msp.ID, true))
	accepted(newKey)
	require.ErrorContains(t, rpc.PDPMSPSetEnabled(ctx, msp.ID+1000, false), "MSP not found")
}
