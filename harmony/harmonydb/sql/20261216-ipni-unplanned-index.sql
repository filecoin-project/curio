-- The IPNI plan backfill selects piecerefs that still have no plan, in piece_cid order.
-- Once every piece is planned this index is empty, so each pass is a no-op lookup.
CREATE INDEX IF NOT EXISTS idx_pdp_piecerefs_ipni_unplanned
    ON pdp_piecerefs (piece_cid)
    WHERE ipni_plan_epoch = 0;
