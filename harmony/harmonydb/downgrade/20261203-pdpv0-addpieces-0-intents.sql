-- Downgrade for 20261203-pdpv0-addpieces-0-intents.sql
-- Drops index and table introduced for durable add intents.
DROP INDEX IF EXISTS idx_pdp_piece_add_intents_signed_hash;
DROP TABLE IF EXISTS pdp_piece_add_intents;
