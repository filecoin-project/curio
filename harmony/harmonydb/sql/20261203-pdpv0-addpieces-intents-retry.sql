-- Extend pdp_piece_add_intents to support revert classification and retries.

ALTER TABLE pdp_piece_add_intents
    ADD COLUMN IF NOT EXISTS extra_data BYTEA,
    ADD COLUMN IF NOT EXISTS retry_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS next_retry_at TIMESTAMP WITH TIME ZONE,
    ADD COLUMN IF NOT EXISTS terminal BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS revert_reason TEXT,
    ADD COLUMN IF NOT EXISTS revert_selector TEXT;

