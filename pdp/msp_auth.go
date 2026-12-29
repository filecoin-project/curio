package pdp

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/drand/kyber/group/edwards25519"
	"github.com/golang-jwt/jwt/v4"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/urlhelper"
)

const (
	MSP_OP_WITNESS_READ      = "witness.read"
	MSP_WITNESS_READ_MAX_TTL = 5 * time.Minute
	MSP_ALG_EDDSA            = "EdDSA"
	MSP_CLOCK_SKEW           = 30 * time.Second
)

var (
	// ErrMSPUnauthenticated means the request carries no acceptable MSP credential.
	ErrMSPUnauthenticated = errors.New("MSP credential rejected")
	// ErrMSPForbidden means the credential is valid and the allowlist does not grant the operation.
	ErrMSPForbidden = errors.New("MSP operation not allowed")
)

var mspParser = jwt.NewParser(jwt.WithValidMethods([]string{MSP_ALG_EDDSA}), jwt.WithoutClaimsValidation())

// MSPGrant is what the allowlist gives the MSP that issued a verified credential.
type MSPGrant struct {
	MSPID            int64
	Issuer           string
	RestrictedPieces bool
}

// MSPVerifier checks MSP credentials against the allowlist in pdp_msps and pdp_msp_keys.
// The allowlist is read on every call, so a revoked key or disabled MSP is refused on the next request.
type MSPVerifier struct {
	db       *harmonydb.DB
	audience string
	now      func() time.Time
}

// NewMSPVerifier returns a verifier for credentials issued to audience. See MSPAudience.
func NewMSPVerifier(db *harmonydb.DB, audience string) *MSPVerifier {
	if audience == "" {
		log.Warn("MSP witness verification is unavailable without a configured audience")
	}
	return &MSPVerifier{db: db, audience: audience, now: time.Now}
}

// MSPAudience returns the aud value an MSP must use for this deployment: the external
// URL's scheme and host. It is empty when the deployment has no usable external URL.
func MSPAudience(cfg *config.HTTPConfig) string {
	if cfg == nil {
		return ""
	}
	u, err := urlhelper.GetExternalURL(cfg)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// VerifyWitness checks the request's bearer credential for a witness read on pieceCID.
// The error wraps ErrMSPUnauthenticated or ErrMSPForbidden; any other error is a server-side failure.
func (v *MSPVerifier) VerifyWitness(r *http.Request, pieceCID string) (MSPGrant, error) {
	if v.audience == "" {
		return MSPGrant{}, xerrors.New("MSP audience is not configured")
	}
	if pieceCID == "" {
		return MSPGrant{}, xerrors.New("witness read needs a piece CID to bind the credential to")
	}

	raw, err := bearerToken(r)
	if err != nil {
		return MSPGrant{}, mspReject(err.Error())
	}

	// The parser wraps every key function error the same way, so the key function keeps a
	// failed lookup (lookupErr) apart from a refused credential (rejectErr).
	var key mspKey
	var lookupErr, rejectErr error
	claims := jwt.MapClaims{}
	token, err := mspParser.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		if _, critical := t.Header["crit"]; critical {
			rejectErr = mspReject("critical header extensions are not supported")
			return nil, rejectErr
		}
		iss, _ := claims["iss"].(string)
		kid, _ := t.Header["kid"].(string)
		if iss == "" || kid == "" {
			rejectErr = mspReject("issuer and key ID are required")
			return nil, rejectErr
		}
		if strings.ContainsRune(iss, 0) || strings.ContainsRune(kid, 0) {
			rejectErr = mspReject("issuer or key ID is not valid")
			return nil, rejectErr
		}

		var found bool
		key, found, lookupErr = v.lookupKey(r.Context(), iss, kid)
		switch {
		case lookupErr != nil:
			if r.Context().Err() == nil {
				log.Error("MSP verification failed to read the allowlist")
			}
			return nil, lookupErr
		case !found:
			rejectErr = mspReject("unknown issuer or key")
		case !key.enabled:
			rejectErr = mspReject("issuer is disabled")
		case key.revoked:
			rejectErr = mspReject("key is revoked")
		case key.alg != t.Method.Alg():
			rejectErr = mspReject("algorithm does not match the registered key")
		case len(key.publicKey) != ed25519.PublicKeySize:
			log.Errorw("Invalid MSP verification key length", "mspID", key.mspID, "length", len(key.publicKey))
			lookupErr = xerrors.Errorf("registered key %q of %q has the wrong size", kid, iss)
			return nil, lookupErr
		}
		if rejectErr != nil {
			return nil, rejectErr
		}
		return ed25519.PublicKey(key.publicKey), nil
	})
	switch {
	case lookupErr != nil:
		return MSPGrant{}, lookupErr
	case rejectErr != nil:
		return MSPGrant{}, rejectErr
	case err != nil:
		return MSPGrant{}, mspReject(err.Error())
	case !token.Valid:
		return MSPGrant{}, mspReject("token is not valid")
	}

	if aud, _ := claims["aud"].(string); aud == "" || aud != v.audience {
		return MSPGrant{}, mspReject("audience does not name this provider")
	}
	exp, ok := mspExpiry(claims["exp"])
	if !ok {
		return MSPGrant{}, mspReject("expiration is missing or not valid")
	}
	now := v.now()
	if err := checkMSPExpiry(exp, now, MSP_WITNESS_READ_MAX_TTL, MSP_CLOCK_SKEW); err != nil {
		return MSPGrant{}, mspReject(err.Error())
	}
	if rawNBF, present := claims["nbf"]; present {
		nbf, ok := rawNBF.(float64)
		if !ok {
			return MSPGrant{}, mspReject("not-before time is not valid")
		}
		latest := now.Add(MSP_CLOCK_SKEW)
		if nbf > float64(latest.Unix())+float64(latest.Nanosecond())/float64(time.Second) {
			return MSPGrant{}, mspReject("credential is not yet valid")
		}
	}
	if op, _ := claims["op"].(string); op != MSP_OP_WITNESS_READ {
		return MSPGrant{}, mspReject("operation does not match")
	}
	if got, _ := claims["pieceCid"].(string); got != pieceCID {
		return MSPGrant{}, mspReject("piece CID does not match")
	}

	if !key.witnessRead {
		return MSPGrant{}, fmt.Errorf("%w: %s", ErrMSPForbidden, MSP_OP_WITNESS_READ)
	}
	iss, _ := claims["iss"].(string)
	return MSPGrant{MSPID: key.mspID, Issuer: iss, RestrictedPieces: key.restrictedPieces}, nil
}

type mspKey struct {
	mspID            int64
	enabled          bool
	witnessRead      bool
	restrictedPieces bool
	alg              string
	publicKey        []byte
	revoked          bool
}

// lookupKey reads the allowlist entry for a nonempty issuer and key ID.
// The caller must reject NUL bytes in both values before querying the database.
func (v *MSPVerifier) lookupKey(ctx context.Context, iss, kid string) (key mspKey, found bool, err error) {
	err = v.db.QueryRow(ctx, `
		SELECT m.id, m.enabled, m.witness_read, m.witness_restricted_pieces, k.alg, k.public_key, k.revoked_at IS NOT NULL
		FROM pdp_msps m
		JOIN pdp_msp_keys k ON k.msp_id = m.id
		WHERE m.issuer = $1 AND k.key_id = $2`, iss, kid).Scan(
		&key.mspID, &key.enabled, &key.witnessRead, &key.restrictedPieces, &key.alg, &key.publicKey, &key.revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return mspKey{}, false, nil
	}
	if err != nil {
		return mspKey{}, false, xerrors.Errorf("looking up MSP key: %w", err)
	}
	return key, true, nil
}

// mspReject classifies a credential failure after the caller has ruled out server errors.
func mspReject(reason string) error {
	return fmt.Errorf("%w: %s", ErrMSPUnauthenticated, reason)
}

// mspExpiry reads the exp claim as whole seconds. ok is false when it is missing or not a usable number.
func mspExpiry(v any) (exp time.Time, ok bool) {
	secs, isNumber := v.(float64)
	if !isNumber || !(secs > 0 && secs < 1e11) {
		return time.Time{}, false
	}
	return time.Unix(int64(secs), 0), true
}

// checkMSPExpiry refuses a credential once now reaches exp plus skew, or when exp is more than maxTTL plus skew ahead.
func checkMSPExpiry(exp, now time.Time, maxTTL, skew time.Duration) error {
	if !now.Before(exp.Add(skew)) {
		return xerrors.New("credential has expired")
	}
	if exp.After(now.Add(maxTTL + skew)) {
		return xerrors.New("credential expires further ahead than this operation allows")
	}
	return nil
}

// ParseMSPJWK reads an Ed25519 public key in JWK form and returns its key ID, algorithm and key.
// A JWK that carries a private key is refused. Errors never quote the input.
func ParseMSPJWK(raw string) (kid, alg string, pub ed25519.PublicKey, err error) {
	var jwk map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &jwk); err != nil {
		return "", "", nil, xerrors.New("the key is not a JSON Web Key")
	}
	if jwk["d"] != nil || jwk["D"] != nil {
		return "", "", nil, xerrors.New("the key contains a private key; register the public key only")
	}
	var kty, crv, encodedKey string
	for name, dst := range map[string]*string{
		"kty": &kty, "crv": &crv, "kid": &kid, "alg": &alg, "x": &encodedKey,
	} {
		if value := jwk[name]; value != nil {
			if err := json.Unmarshal(value, dst); err != nil {
				return "", "", nil, xerrors.New("the key is not a JSON Web Key")
			}
		}
	}
	if kty != "OKP" || crv != "Ed25519" {
		return "", "", nil, xerrors.New("the key must be an Ed25519 key (kty OKP, crv Ed25519)")
	}
	if alg != "" && alg != MSP_ALG_EDDSA {
		return "", "", nil, xerrors.New("the key must be for the EdDSA algorithm")
	}
	if kid == "" {
		return "", "", nil, xerrors.New("the key needs a key ID (kid)")
	}
	x, err := base64.RawURLEncoding.DecodeString(encodedKey)
	if err != nil || len(x) != ed25519.PublicKeySize {
		return "", "", nil, xerrors.New("the public key (x) must be 32 bytes in base64url")
	}
	if mspWeakKey(x) {
		return "", "", nil, xerrors.New("the public key is a known weak key; ask the MSP for its real public key")
	}
	if err := new(edwards25519.Curve).Point().UnmarshalBinary(x); err != nil {
		return "", "", nil, xerrors.New("invalid Ed25519 public key")
	}
	return kid, MSP_ALG_EDDSA, ed25519.PublicKey(x), nil
}

// mspWeakKeys are the Ed25519 public keys of small order, in hex with the sign bit cleared.
// Anyone can produce a valid signature for these without a private key.
var mspWeakKeys = map[string]bool{
	"0000000000000000000000000000000000000000000000000000000000000000": true,
	"0100000000000000000000000000000000000000000000000000000000000000": true,
	"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05": true,
	"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a": true,
	"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f": true,
	"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f": true,
	"eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f": true,
}

// mspWeakKey reports whether pub, which must be 32 bytes, is one of mspWeakKeys.
func mspWeakKey(pub []byte) bool {
	masked := append([]byte(nil), pub...)
	masked[len(masked)-1] &= 0x7f
	return mspWeakKeys[hex.EncodeToString(masked)]
}
