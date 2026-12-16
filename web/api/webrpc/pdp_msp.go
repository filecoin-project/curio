package webrpc

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/filecoin-project/curio/pdp"
)

// PDPMSPKey is a public key registered for an MSP.
type PDPMSPKey struct {
	ID        int64      `db:"id" json:"id"`
	MSPID     int64      `db:"msp_id" json:"-"`
	KID       string     `db:"key_id" json:"kid"`
	Alg       string     `db:"alg" json:"alg"`
	CreatedAt time.Time  `db:"created_at" json:"created_at"`
	RevokedAt *time.Time `db:"revoked_at" json:"revoked_at"`
}

// PDPMSP is an MSP on the allowlist with its permissions and keys.
type PDPMSP struct {
	ID                      int64       `db:"id" json:"id"`
	Issuer                  string      `db:"issuer" json:"issuer"`
	Enabled                 bool        `db:"enabled" json:"enabled"`
	WitnessRead             bool        `db:"witness_read" json:"witness_read"`
	WitnessRestrictedPieces bool        `db:"witness_restricted_pieces" json:"witness_restricted_pieces"`
	CreatedAt               time.Time   `db:"created_at" json:"created_at"`
	Keys                    []PDPMSPKey `db:"-" json:"keys"`
}

type PDPMSPListResult struct {
	Audience string   `json:"audience"`
	MSPs     []PDPMSP `json:"msps"`
}

// PDPMSPList returns the MSP allowlist and this node's audience.
func (a *WebRPC) PDPMSPList(ctx context.Context) (PDPMSPListResult, error) {
	out := PDPMSPListResult{MSPs: []PDPMSP{}}
	if a.Deps.Cfg != nil {
		out.Audience = pdp.MSPAudience(&a.Deps.Cfg.HTTP)
	}

	err := a.Deps.DB.Select(ctx, &out.MSPs, `
		SELECT id, issuer, enabled, witness_read, witness_restricted_pieces, created_at
		FROM pdp_msps ORDER BY issuer`)
	if err != nil {
		log.Errorf("PDPMSPList: reading MSPs: %v", err)
		return PDPMSPListResult{}, fmt.Errorf("failed to load the MSP list")
	}
	var keys []PDPMSPKey
	err = a.Deps.DB.Select(ctx, &keys, `
		SELECT id, msp_id, key_id, alg, created_at, revoked_at
		FROM pdp_msp_keys ORDER BY created_at, id`)
	if err != nil {
		log.Errorf("PDPMSPList: reading MSP keys: %v", err)
		return PDPMSPListResult{}, fmt.Errorf("failed to load the MSP list")
	}

	byMSP := make(map[int64][]PDPMSPKey, len(out.MSPs))
	for _, k := range keys {
		byMSP[k.MSPID] = append(byMSP[k.MSPID], k)
	}
	for i := range out.MSPs {
		out.MSPs[i].Keys = byMSP[out.MSPs[i].ID]
		if out.MSPs[i].Keys == nil {
			out.MSPs[i].Keys = []PDPMSPKey{}
		}
	}
	return out, nil
}

// PDPMSPAdd puts an MSP on the allowlist.
func (a *WebRPC) PDPMSPAdd(ctx context.Context, issuer string, witnessRead, restrictedPieces bool) error {
	issuer = strings.TrimSpace(issuer)
	if issuer == "" {
		return fmt.Errorf("issuer cannot be empty")
	}

	restrictedPieces = witnessRead && restrictedPieces
	n, err := a.Deps.DB.Exec(ctx, `
		INSERT INTO pdp_msps (issuer, witness_read, witness_restricted_pieces) VALUES ($1, $2, $3)
		ON CONFLICT (issuer) DO NOTHING`, issuer, witnessRead, restrictedPieces)
	if err != nil {
		log.Errorf("PDPMSPAdd: inserting MSP: %v", err)
		return fmt.Errorf("failed to add the MSP")
	}
	if n == 0 {
		return fmt.Errorf("an MSP with this issuer already exists")
	}
	return nil
}

// PDPMSPSetEnabled disables an MSP or enables it again.
func (a *WebRPC) PDPMSPSetEnabled(ctx context.Context, id int64, enabled bool) error {
	n, err := a.Deps.DB.Exec(ctx, `UPDATE pdp_msps SET enabled = $2 WHERE id = $1`, id, enabled)
	if err != nil {
		log.Errorf("PDPMSPSetEnabled: updating MSP %d: %v", id, err)
		return fmt.Errorf("failed to update the MSP")
	}
	if n == 0 {
		return fmt.Errorf("MSP not found")
	}
	return nil
}

// PDPMSPSetPermissions replaces the operations an MSP may perform.
func (a *WebRPC) PDPMSPSetPermissions(ctx context.Context, id int64, witnessRead, restrictedPieces bool) error {
	restrictedPieces = witnessRead && restrictedPieces
	n, err := a.Deps.DB.Exec(ctx, `
		UPDATE pdp_msps SET witness_read = $2, witness_restricted_pieces = $3 WHERE id = $1`,
		id, witnessRead, restrictedPieces)
	if err != nil {
		log.Errorf("PDPMSPSetPermissions: updating MSP %d: %v", id, err)
		return fmt.Errorf("failed to update the MSP")
	}
	if n == 0 {
		return fmt.Errorf("MSP not found")
	}
	return nil
}

// PDPMSPAddKey registers a public key, given as a JWK, for an MSP.
func (a *WebRPC) PDPMSPAddKey(ctx context.Context, mspID int64, jwk string) error {
	kid, alg, pub, err := pdp.ParseMSPJWK(jwk)
	if err != nil {
		return err
	}

	n, err := a.Deps.DB.Exec(ctx, `
		INSERT INTO pdp_msp_keys (msp_id, key_id, alg, public_key)
		SELECT id, $2, $3, $4 FROM pdp_msps WHERE id = $1
		ON CONFLICT DO NOTHING`, mspID, kid, alg, []byte(pub))
	if err != nil {
		log.Errorf("PDPMSPAddKey: inserting key for MSP %d: %v", mspID, err)
		return fmt.Errorf("failed to add the key")
	}
	if n > 0 {
		return nil
	}

	var mspExists, kidExists bool
	err = a.Deps.DB.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pdp_msps WHERE id = $1),
		       EXISTS (SELECT 1 FROM pdp_msp_keys WHERE msp_id = $1 AND key_id = $2)`, mspID, kid).Scan(&mspExists, &kidExists)
	if err != nil {
		log.Errorf("PDPMSPAddKey: checking MSP %d: %v", mspID, err)
		return fmt.Errorf("failed to add the key")
	}
	if !mspExists {
		return fmt.Errorf("MSP not found")
	}
	if kidExists {
		return fmt.Errorf("this MSP already has a key with that key ID; a key ID cannot be registered twice")
	}
	return fmt.Errorf("this MSP already has this public key under another key ID; a public key cannot be registered twice")
}

// PDPMSPRevokeKey revokes a key. Revocation is permanent.
func (a *WebRPC) PDPMSPRevokeKey(ctx context.Context, keyID int64) error {
	n, err := a.Deps.DB.Exec(ctx, `
		UPDATE pdp_msp_keys SET revoked_at = NOW() WHERE id = $1 AND revoked_at IS NULL`, keyID)
	if err != nil {
		log.Errorf("PDPMSPRevokeKey: revoking key %d: %v", keyID, err)
		return fmt.Errorf("failed to revoke the key")
	}
	if n == 0 {
		return fmt.Errorf("key not found or already revoked")
	}
	return nil
}
