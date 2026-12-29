package pdp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yugabyte/pgx/v5/pgconn"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
)

const (
	mspTestAudience   = "https://sp.example.com"
	mspTestPiece      = "bafkzcibcaablqfyjsvd3rrmqmd7n4f7i73ybzuxfq4p4za6lft2jeaaaaguxefq"
	mspTestOtherPiece = "bafkzcibeqcaaie6u4ruytxjvjfrzrwa37wjsotj6ohv3z3xvq42lssx2vsgvk3iq"
)

var mspTestNow = time.Unix(1_800_000_000, 0)

type mspTestToken struct {
	key      ed25519.PrivateKey
	header   map[string]any
	claims   map[string]any
	pieceCID string
	tamper   func(t *testing.T, signed string) string
}

func mspTestBaseline(issuer, kid string, key ed25519.PrivateKey) mspTestToken {
	return mspTestToken{
		key:    key,
		header: map[string]any{"alg": MSP_ALG_EDDSA, "typ": "JWT", "kid": kid},
		claims: map[string]any{
			"iss":      issuer,
			"aud":      mspTestAudience,
			"exp":      mspTestNow.Add(time.Minute).Unix(),
			"op":       MSP_OP_WITNESS_READ,
			"pieceCid": mspTestPiece,
		},
		pieceCID: mspTestPiece,
	}
}

// sign builds the compact form by hand, the way Rhizome's signer does.
func (tok mspTestToken) sign(t *testing.T) string {
	t.Helper()
	header, err := json.Marshal(tok.header)
	require.NoError(t, err)
	payload, err := json.Marshal(tok.claims)
	require.NoError(t, err)
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	signed := unsigned + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(tok.key, []byte(unsigned)))
	if tok.tamper != nil {
		signed = tok.tamper(t, signed)
	}
	return signed
}

func (tok mspTestToken) verify(t *testing.T, v *MSPVerifier) (MSPGrant, error) {
	t.Helper()
	return v.VerifyWitness(mspTestRequest(tok.sign(t)), tok.pieceCID)
}

func mspTestRequest(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func mspTestVerifier(db *harmonydb.DB, audience string) *MSPVerifier {
	v := NewMSPVerifier(db, audience)
	v.now = func() time.Time { return mspTestNow }
	return v
}

func mspTestAddMSP(t *testing.T, db *harmonydb.DB, issuer string, witnessRead, restricted bool) int64 {
	t.Helper()
	var id int64
	err := db.QueryRow(context.Background(), `
		INSERT INTO pdp_msps (issuer, witness_read, witness_restricted_pieces) VALUES ($1, $2, $3) RETURNING id`,
		issuer, witnessRead, restricted).Scan(&id)
	require.NoError(t, err)
	return id
}

func mspTestAddKey(t *testing.T, db *harmonydb.DB, mspID int64, kid string) ed25519.PrivateKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, err = db.Exec(context.Background(), `
		INSERT INTO pdp_msp_keys (msp_id, key_id, alg, public_key) VALUES ($1, $2, $3, $4)`,
		mspID, kid, MSP_ALG_EDDSA, []byte(pub))
	require.NoError(t, err)
	return priv
}

func mspTestRevoke(t *testing.T, db *harmonydb.DB, mspID int64, kid string) {
	t.Helper()
	n, err := db.Exec(context.Background(), `
		UPDATE pdp_msp_keys SET revoked_at = NOW() WHERE msp_id = $1 AND key_id = $2`, mspID, kid)
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

func requireMSPServerError(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrMSPUnauthenticated)
	require.NotErrorIs(t, err, ErrMSPForbidden)
}

func TestMSPVerify(t *testing.T) {
	db, err := harmonydb.NewFromConfigWithITestID(t)
	require.NoError(t, err)
	v := mspTestVerifier(db, mspTestAudience)

	t.Run("database enforces the Ed25519 public key size", func(t *testing.T) {
		mspID := mspTestAddMSP(t, db, "https://key-size.msp.example", true, false)
		for _, size := range []int{ed25519.PublicKeySize - 1, ed25519.PublicKeySize + 1} {
			_, err := db.Exec(t.Context(), `
				INSERT INTO pdp_msp_keys (msp_id, key_id, alg, public_key) VALUES ($1, $2, $3, $4)`,
				mspID, "key-1", MSP_ALG_EDDSA, make([]byte, size))
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr, "public key size %d", size)
			require.Equal(t, "23514", pgErr.Code, "public key size %d", size)
		}
		mspTestAddKey(t, db, mspID, "key-1")
	})

	t.Run("different issuers can use the same key ID", func(t *testing.T) {
		const first, second = "https://first.msp.example", "https://second.msp.example"
		firstID := mspTestAddMSP(t, db, first, true, false)
		secondID := mspTestAddMSP(t, db, second, true, false)
		firstKey := mspTestAddKey(t, db, firstID, "shared-id")
		secondKey := mspTestAddKey(t, db, secondID, "shared-id")

		grant, err := mspTestBaseline(first, "shared-id", firstKey).verify(t, v)
		require.NoError(t, err)
		require.Equal(t, firstID, grant.MSPID)
		grant, err = mspTestBaseline(second, "shared-id", secondKey).verify(t, v)
		require.NoError(t, err)
		require.Equal(t, secondID, grant.MSPID)
	})

	t.Run("accepts every registered key of an MSP", func(t *testing.T) {
		const issuer = "https://accept.msp.example"
		mspID := mspTestAddMSP(t, db, issuer, true, true)
		first := mspTestAddKey(t, db, mspID, "key-1")
		second := mspTestAddKey(t, db, mspID, "key-2")

		grant, err := mspTestBaseline(issuer, "key-1", first).verify(t, v)
		require.NoError(t, err)
		require.Equal(t, MSPGrant{MSPID: mspID, Issuer: issuer, RestrictedPieces: true}, grant)

		_, err = mspTestBaseline(issuer, "key-2", second).verify(t, v)
		require.NoError(t, err)

		futureIAT := mspTestBaseline(issuer, "key-1", first)
		futureIAT.claims["iat"] = mspTestNow.Add(time.Hour).Unix()
		_, err = futureIAT.verify(t, v)
		require.NoError(t, err)
	})

	t.Run("checks the optional not-before time", func(t *testing.T) {
		const issuer = "https://nbf.msp.example"
		mspID := mspTestAddMSP(t, db, issuer, true, false)
		key := mspTestAddKey(t, db, mspID, "key-1")
		now := float64(mspTestNow.Unix())
		fractional := NewMSPVerifier(db, mspTestAudience)
		fractional.now = func() time.Time { return mspTestNow.Add(500 * time.Millisecond) }
		for _, tc := range []struct {
			name     string
			verifier *MSPVerifier
			nbf      any
			reason   string
		}{
			{"within skew", v, now + 29.9, ""},
			{"exactly at skew", v, now + 30, ""},
			{"past skew", v, now + 30.1, "credential is not yet valid"},
			{"fractional clock within skew", fractional, 1_800_000_030.4, ""},
			{"fractional clock exactly at skew", fractional, 1_800_000_030.5, ""},
			{"fractional clock past skew", fractional, 1_800_000_030.6, "credential is not yet valid"},
			{"null", fractional, nil, "not-before time is not valid"},
			{"string", fractional, "1800000000", "not-before time is not valid"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tok := mspTestBaseline(issuer, "key-1", key)
				tok.claims["nbf"] = tc.nbf
				_, err := tok.verify(t, tc.verifier)
				if tc.reason == "" {
					require.NoError(t, err)
					return
				}
				require.ErrorIs(t, err, ErrMSPUnauthenticated)
				require.ErrorContains(t, err, tc.reason)
			})
		}
	})

	t.Run("rejects a credential that fails any one check", func(t *testing.T) {
		const issuer = "https://reject.msp.example"
		mspID := mspTestAddMSP(t, db, issuer, true, false)
		key := mspTestAddKey(t, db, mspID, "key-1")
		revoked := mspTestAddKey(t, db, mspID, "key-revoked")
		mspTestRevoke(t, db, mspID, "key-revoked")

		const disabledIssuer = "https://disabled.msp.example"
		disabledID := mspTestAddMSP(t, db, disabledIssuer, true, false)
		disabledKey := mspTestAddKey(t, db, disabledID, "key-1")
		_, err := db.Exec(context.Background(), `UPDATE pdp_msps SET enabled = FALSE WHERE id = $1`, disabledID)
		require.NoError(t, err)

		_, unregistered, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)

		_, err = mspTestBaseline(issuer, "key-1", key).verify(t, v)
		require.NoError(t, err, "the baseline credential must pass before any single change is tested")

		cases := []struct {
			name   string
			change func(tok *mspTestToken)
			reason string
		}{
			{"signed with a key that is not registered", func(tok *mspTestToken) { tok.key = unregistered }, "verification error"},
			{"payload changed after signing", func(tok *mspTestToken) {
				tok.pieceCID = mspTestOtherPiece
				tok.tamper = func(t *testing.T, signed string) string {
					forged := mspTestBaseline(issuer, "key-1", key)
					forged.claims["pieceCid"] = mspTestOtherPiece
					payload, err := json.Marshal(forged.claims)
					require.NoError(t, err)
					parts := strings.Split(signed, ".")
					parts[1] = base64.RawURLEncoding.EncodeToString(payload)
					return strings.Join(parts, ".")
				}
			}, "verification error"},
			{"unknown issuer", func(tok *mspTestToken) { tok.claims["iss"] = "https://nobody.msp.example" }, "unknown issuer or key"},
			{"disabled issuer", func(tok *mspTestToken) {
				tok.claims["iss"] = disabledIssuer
				tok.key = disabledKey
			}, "issuer is disabled"},
			{"unknown key ID", func(tok *mspTestToken) { tok.header["kid"] = "key-unknown" }, "unknown issuer or key"},
			{"revoked key", func(tok *mspTestToken) {
				tok.header["kid"] = "key-revoked"
				tok.key = revoked
			}, "key is revoked"},
			{"key ID missing", func(tok *mspTestToken) { delete(tok.header, "kid") }, "issuer and key ID are required"},
			{"critical header extension", func(tok *mspTestToken) {
				tok.header["crit"] = []string{"x-bind"}
				tok.header["x-bind"] = true
			}, "critical header extensions are not supported"},
			{"key ID with a NUL byte", func(tok *mspTestToken) { tok.header["kid"] = "key-1\x00" }, "issuer or key ID is not valid"},
			{"issuer with a NUL byte", func(tok *mspTestToken) { tok.claims["iss"] = issuer + "\x00" }, "issuer or key ID is not valid"},
			{"another algorithm", func(tok *mspTestToken) { tok.header["alg"] = "HS256" }, "signing method"},
			{"audience for another provider", func(tok *mspTestToken) { tok.claims["aud"] = "https://other-sp.example.com" }, "audience"},
			{"audience missing", func(tok *mspTestToken) { delete(tok.claims, "aud") }, "audience"},
			{"audience as a list", func(tok *mspTestToken) { tok.claims["aud"] = []string{mspTestAudience} }, "audience"},
			{"expiration missing", func(tok *mspTestToken) { delete(tok.claims, "exp") }, "expiration is missing or not valid"},
			{"expiration in milliseconds", func(tok *mspTestToken) { tok.claims["exp"] = mspTestNow.Add(time.Minute).UnixMilli() }, "expiration is missing or not valid"},
			{"expired", func(tok *mspTestToken) { tok.claims["exp"] = mspTestNow.Add(-time.Hour).Unix() }, "expired"},
			{"expiry fraction is cut, not rounded", func(tok *mspTestToken) {
				tok.claims["exp"] = float64(mspTestNow.Add(-MSP_CLOCK_SKEW).Unix()) + 0.9
			}, "expired"},
			{"expires further ahead than allowed", func(tok *mspTestToken) { tok.claims["exp"] = mspTestNow.Add(time.Hour).Unix() }, "further ahead"},
			{"operation missing", func(tok *mspTestToken) { delete(tok.claims, "op") }, "operation does not match"},
			{"another operation", func(tok *mspTestToken) { tok.claims["op"] = "tus.create" }, "operation does not match"},
			{"another piece", func(tok *mspTestToken) { tok.claims["pieceCid"] = mspTestOtherPiece }, "piece CID does not match"},
			{"piece CID missing", func(tok *mspTestToken) { delete(tok.claims, "pieceCid") }, "piece CID does not match"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tok := mspTestBaseline(issuer, "key-1", key)
				tc.change(&tok)
				_, err := tok.verify(t, v)
				require.ErrorIs(t, err, ErrMSPUnauthenticated)
				require.ErrorContains(t, err, tc.reason)
			})
		}

		t.Run("no credential", func(t *testing.T) {
			_, err := v.VerifyWitness(mspTestRequest(""), mspTestPiece)
			require.ErrorIs(t, err, ErrMSPUnauthenticated)
			require.ErrorContains(t, err, "missing Authorization header")
		})
	})

	t.Run("forbids an operation the allowlist does not grant", func(t *testing.T) {
		const issuer = "https://no-permission.msp.example"
		mspID := mspTestAddMSP(t, db, issuer, false, true)
		key := mspTestAddKey(t, db, mspID, "key-1")

		_, err := mspTestBaseline(issuer, "key-1", key).verify(t, v)
		require.ErrorIs(t, err, ErrMSPForbidden)
		require.NotErrorIs(t, err, ErrMSPUnauthenticated)
		require.EqualError(t, err, "MSP operation not allowed: witness.read")
	})

	t.Run("reports the caller's mistakes as server errors", func(t *testing.T) {
		const issuer = "https://caller.msp.example"
		mspID := mspTestAddMSP(t, db, issuer, true, false)
		key := mspTestAddKey(t, db, mspID, "key-1")

		tok := mspTestBaseline(issuer, "key-1", key)
		_, err := v.VerifyWitness(mspTestRequest(tok.sign(t)), "")
		requireMSPServerError(t, err)

		_, err = tok.verify(t, mspTestVerifier(db, ""))
		requireMSPServerError(t, err)
	})

	t.Run("reports an allowlist read failure as a server error", func(t *testing.T) {
		const issuer = "https://lookup.msp.example"
		mspID := mspTestAddMSP(t, db, issuer, true, false)
		key := mspTestAddKey(t, db, mspID, "key-1")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		tok := mspTestBaseline(issuer, "key-1", key)
		_, err := v.VerifyWitness(mspTestRequest(tok.sign(t)).WithContext(ctx), tok.pieceCID)
		requireMSPServerError(t, err)
	})

	t.Run("revoking a key or disabling an MSP reaches every instance at once", func(t *testing.T) {
		const issuer = "https://rotate.msp.example"
		mspID := mspTestAddMSP(t, db, issuer, true, false)
		oldKey := mspTestAddKey(t, db, mspID, "key-old")
		newKey := mspTestAddKey(t, db, mspID, "key-new")
		oldTok := mspTestBaseline(issuer, "key-old", oldKey)
		newTok := mspTestBaseline(issuer, "key-new", newKey)

		other := mspTestVerifier(db, mspTestAudience)
		for _, instance := range []*MSPVerifier{v, other} {
			_, err := oldTok.verify(t, instance)
			require.NoError(t, err)
			_, err = newTok.verify(t, instance)
			require.NoError(t, err)
		}

		mspTestRevoke(t, db, mspID, "key-old")
		restarted := mspTestVerifier(db, mspTestAudience)
		for _, instance := range []*MSPVerifier{v, other, restarted} {
			_, err := oldTok.verify(t, instance)
			require.ErrorIs(t, err, ErrMSPUnauthenticated)
			require.EqualError(t, err, "MSP credential rejected: key is revoked")
			_, err = newTok.verify(t, instance)
			require.NoError(t, err)
		}

		_, err := db.Exec(context.Background(), `UPDATE pdp_msps SET enabled = FALSE WHERE id = $1`, mspID)
		require.NoError(t, err)
		for _, instance := range []*MSPVerifier{v, other, restarted} {
			_, err := newTok.verify(t, instance)
			require.ErrorIs(t, err, ErrMSPUnauthenticated)
			require.ErrorContains(t, err, "issuer is disabled")
		}
	})
}

func TestCheckMSPExpiry(t *testing.T) {
	const maxTTL, skew = 5 * time.Minute, 30 * time.Second
	cases := []struct {
		name   string
		exp    time.Time
		reason string
	}{
		{"well within the window", mspTestNow.Add(time.Minute), ""},
		{"just expired, inside the skew", mspTestNow.Add(-skew + time.Second), ""},
		{"expired by exactly the skew", mspTestNow.Add(-skew), "expired"},
		{"exactly the longest lifetime plus skew", mspTestNow.Add(maxTTL + skew), ""},
		{"one second past the longest lifetime plus skew", mspTestNow.Add(maxTTL + skew + time.Second), "further ahead"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkMSPExpiry(tc.exp, mspTestNow, maxTTL, skew)
			if tc.reason == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.reason)
		})
	}
}

// Each listed key must really be weak: a signature made of the identity point and a zero scalar
// verifies for it on some message. If every entry fails after a Go upgrade, the standard library
// has started refusing these keys itself.
func TestMSPWeakKeys(t *testing.T) {
	forged := make([]byte, ed25519.SignatureSize)
	forged[0] = 1
	forgeable := func(pub []byte) bool {
		for i := range 512 {
			if ed25519.Verify(pub, []byte{byte(i), byte(i >> 8)}, forged) {
				return true
			}
		}
		return false
	}

	require.Len(t, mspWeakKeys, 7)
	for encoded := range mspWeakKeys {
		key, err := hex.DecodeString(encoded)
		require.NoError(t, err)
		withSign := append([]byte(nil), key...)
		withSign[len(withSign)-1] |= 0x80
		for _, pub := range [][]byte{key, withSign} {
			require.True(t, forgeable(pub), "%x is listed as weak", pub)
			require.True(t, mspWeakKey(pub), "%x", pub)
		}
	}

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	require.False(t, forgeable(pub))
	require.False(t, mspWeakKey(pub))
}

func TestMSPAudience(t *testing.T) {
	t.Setenv("DEV_CURIO_EXTERNAL_URL", "")
	require.Empty(t, MSPAudience(nil))
	require.Empty(t, MSPAudience(&config.HTTPConfig{}))
	require.Empty(t, MSPAudience(&config.HTTPConfig{ListenAddress: "0.0.0.0:12310"}))
	require.Contains(t, MSPAudience(&config.HTTPConfig{DomainName: "sp.example.com", ListenAddress: "0.0.0.0:12310"}), "://sp.example.com")

	t.Setenv("DEV_CURIO_EXTERNAL_URL", "https://sp.example.com:8443/pdp/")
	require.Equal(t, "https://sp.example.com:8443", MSPAudience(&config.HTTPConfig{}))
}

func TestParseMSPJWK(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	x := base64.RawURLEncoding.EncodeToString(pub)
	jwk := func(fields map[string]any) string {
		out := map[string]any{"kty": "OKP", "crv": "Ed25519", "kid": "key-1", "x": x}
		for name, value := range fields {
			if value == nil {
				delete(out, name)
				continue
			}
			out[name] = value
		}
		b, err := json.Marshal(out)
		require.NoError(t, err)
		return string(b)
	}

	accepted := []string{
		jwk(nil),
		jwk(map[string]any{"alg": "EdDSA", "use": "sig"}),
		jwk(map[string]any{"alg": ""}),
		`{"kty":"OKP","crv":"Ed25519","kid":"key-1","alg":null,"x":"` + x + `"}`,
		`{"kty":"OKP","crv":"Ed25519","kid":"key-1","KID":"other","x":"` + x + `"}`,
		`{"kty":"OKP","crv":"Ed25519","KID":"other","kid":"key-1","x":"` + x + `"}`,
		`{"kty":"OKP","crv":"Ed25519","kid":"key-1","x":"` + x + `","X":"other","alg":"EdDSA","ALG":"ES256"}`,
		jwk(map[string]any{"ALG": "ES256"}),
		`{"kty":"OKP","crv":"Ed25519","kid":"key-1","alg":1,"alg":null,"x":"` + x + `"}`,
	}
	for _, raw := range accepted {
		kid, alg, got, err := ParseMSPJWK(raw)
		require.NoError(t, err)
		require.Equal(t, "key-1", kid)
		require.Equal(t, MSP_ALG_EDDSA, alg)
		require.Equal(t, pub, got)
	}

	seed := base64.RawURLEncoding.EncodeToString(priv.Seed())
	// Go's edwards25519.TestInvalidEncodings point in base64url.
	const invalidPoint = "7________________________________________38"
	rejected := map[string]struct{ raw, reason string }{
		"private key":       {jwk(map[string]any{"d": seed}), "private key"},
		"null private key":  {`{"kty":"OKP","crv":"Ed25519","kid":"key-1","d":null,"x":"` + x + `"}`, "private key"},
		"uppercase D":       {`{"kty":"OKP","crv":"Ed25519","kid":"key-1","D":null,"x":"` + x + `"}`, "private key"},
		"uppercase KTY":     {jwk(map[string]any{"kty": nil, "KTY": "OKP"}), "Ed25519 key"},
		"uppercase CRV":     {jwk(map[string]any{"crv": nil, "CRV": "Ed25519"}), "Ed25519 key"},
		"uppercase KID":     {jwk(map[string]any{"kid": nil, "KID": "key-1"}), "key ID"},
		"uppercase X":       {jwk(map[string]any{"x": nil, "X": x}), "32 bytes"},
		"non-string alg":    {jwk(map[string]any{"alg": 1}), "not a JSON Web Key"},
		"another key type":  {jwk(map[string]any{"kty": "EC"}), "Ed25519 key"},
		"another curve":     {jwk(map[string]any{"crv": "X25519"}), "Ed25519 key"},
		"another algorithm": {jwk(map[string]any{"alg": "ES256"}), "EdDSA algorithm"},
		"no key ID":         {jwk(map[string]any{"kid": nil}), "key ID"},
		"short key":         {jwk(map[string]any{"x": base64.RawURLEncoding.EncodeToString(pub[:16])}), "32 bytes"},
		"invalid point":     {jwk(map[string]any{"x": invalidPoint}), "invalid Ed25519 public key"},
		"all-zero key":      {jwk(map[string]any{"x": base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize))}), "weak key"},
		"not JSON":          {"-----BEGIN PUBLIC KEY-----", "not a JSON Web Key"},
	}
	for name, tc := range rejected {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := ParseMSPJWK(tc.raw)
			require.ErrorContains(t, err, tc.reason)
			require.NotContains(t, err.Error(), seed)
		})
	}
}
