-- Downgrade for 20261203-pdpv0-addpieces-intent-payercost.sql
-- Removes persisted payer cost columns from pdp_piece_add_intents.
ALTER TABLE IF EXISTS pdp_piece_add_intents
    DROP COLUMN IF EXISTS payer_lockup_delta,
    DROP COLUMN IF EXISTS payer_rate_delta,
    DROP COLUMN IF EXISTS payer_one_time,
    DROP COLUMN IF EXISTS payer_token;
