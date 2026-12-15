ALTER TABLE pdp_piecerefs ADD COLUMN IF NOT EXISTS ipni_not_before TIMESTAMPTZ DEFAULT NULL;

DROP TABLE IF EXISTS pdp_ipni_ad;

ALTER TABLE pdp_piecerefs DROP COLUMN IF EXISTS ipni_plan_epoch;
