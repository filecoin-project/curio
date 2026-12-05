-- Downgrade for 20261203-pdpv0-addpieces-intents-retry.sql
-- Removes retry/classification columns from pdp_piece_add_intents.
ALTER TABLE IF EXISTS pdp_piece_add_intents
    DROP COLUMN IF EXISTS extra_data,
    DROP COLUMN IF EXISTS retry_count,
    DROP COLUMN IF EXISTS next_retry_at,
    DROP COLUMN IF EXISTS terminal,
    DROP COLUMN IF EXISTS revert_reason,
    DROP COLUMN IF EXISTS revert_selector;
