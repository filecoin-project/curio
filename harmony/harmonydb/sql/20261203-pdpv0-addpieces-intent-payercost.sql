-- Persist payer cost computed at AddPieces preflight on the intent row.
-- Values are in token base units; token is an ERC20 address string.
ALTER TABLE IF EXISTS pdp_piece_add_intents
    ADD COLUMN IF NOT EXISTS payer_lockup_delta NUMERIC(78, 0),
    ADD COLUMN IF NOT EXISTS payer_rate_delta   NUMERIC(78, 0),
    ADD COLUMN IF NOT EXISTS payer_one_time     NUMERIC(78, 0),
    ADD COLUMN IF NOT EXISTS payer_token        TEXT;

