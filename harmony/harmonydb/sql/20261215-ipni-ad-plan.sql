-- Placement writes the complete advertisement set for a piece.
-- ipni_plan_epoch 0 means no plan yet; a positive value means pdp_ipni_ad is authoritative.
ALTER TABLE pdp_piecerefs ADD COLUMN IF NOT EXISTS ipni_plan_epoch BIGINT NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS pdp_ipni_ad (
    piece_cid TEXT NOT NULL,
    piece_size BIGINT NOT NULL,
    context_id BYTEA NOT NULL,
    metadata BYTEA NOT NULL,
    slot INT NOT NULL,
    entries_kind SMALLINT NOT NULL,
    entries BYTEA NOT NULL DEFAULT ''::BYTEA,
    PRIMARY KEY (piece_cid, piece_size, context_id)
);

-- Wait timer for unplaced pieces is replaced by the plan gate.
ALTER TABLE pdp_piecerefs DROP COLUMN IF EXISTS ipni_not_before;
