-- Placement bumps ipni_epoch when it requests another IPNI pass.
-- A task that claimed the previous epoch does not clear needs_ipni.
ALTER TABLE pdp_piecerefs ADD COLUMN IF NOT EXISTS ipni_epoch BIGINT NOT NULL DEFAULT 0;
