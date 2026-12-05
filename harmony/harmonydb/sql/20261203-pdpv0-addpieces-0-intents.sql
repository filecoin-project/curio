-- Durable idempotency for PDP addPieces requests.
-- Tracks an add intent keyed by (service, data_set, extra_data_hash) so
-- handlers can record the intent before broadcasting and safely de-dupe.
-- Stores the eventual signed tx hash to link status endpoints.
-- 
-- This table is independent from message_waits_eth to keep confirmation
-- records prunable without cascading here.

CREATE TABLE IF NOT EXISTS pdp_piece_add_intents (
    id BIGSERIAL PRIMARY KEY,
    service TEXT NOT NULL REFERENCES pdp_services(service_label) ON DELETE CASCADE,
    data_set BIGINT NOT NULL,
    -- Hash of the exact extraData bytes supplied to addPieces (sha256).
    extra_data_hash BYTEA NOT NULL,
    -- The signed tx hash once available; NULL while unsent or before send returns.
    signed_hash TEXT,
    -- Exact extraData bytes, kept so a failed add can be rebuilt and resent.
    extra_data BYTEA,
    retry_count INTEGER NOT NULL DEFAULT 0,
    next_retry_at TIMESTAMP WITH TIME ZONE,
    terminal BOOLEAN NOT NULL DEFAULT FALSE,
    revert_reason TEXT,
    revert_selector TEXT,
    -- Optional marker for internal correlation if needed later.
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (service, data_set, extra_data_hash)
);

-- Helpful index for looking up by signed hash from status endpoints.
CREATE INDEX IF NOT EXISTS idx_pdp_piece_add_intents_signed_hash
    ON pdp_piece_add_intents (signed_hash);

