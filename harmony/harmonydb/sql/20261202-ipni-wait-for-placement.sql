-- An unplaced piece keeps needs_ipni and is skipped until this time.
-- Placement chooses open-pieces or acl-pieces; the IPNI task does not guess.
ALTER TABLE pdp_piecerefs ADD COLUMN IF NOT EXISTS ipni_not_before TIMESTAMPTZ DEFAULT NULL;
