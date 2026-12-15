-- MSPs whose signed credentials this deployment accepts, and what each may do.
CREATE TABLE IF NOT EXISTS pdp_msps (
    id BIGSERIAL PRIMARY KEY,
    issuer TEXT NOT NULL UNIQUE,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    witness_read BOOLEAN NOT NULL DEFAULT FALSE,
    witness_restricted_pieces BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A revoked key stays in the table, so its key ID and public key cannot be registered again for the same MSP.
CREATE TABLE IF NOT EXISTS pdp_msp_keys (
    id BIGSERIAL PRIMARY KEY,
    msp_id BIGINT NOT NULL REFERENCES pdp_msps(id),
    key_id TEXT NOT NULL,
    alg TEXT NOT NULL,
    public_key BYTEA NOT NULL CHECK (octet_length(public_key) = 32),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at TIMESTAMPTZ,
    UNIQUE (msp_id, key_id),
    UNIQUE (msp_id, public_key)
);
