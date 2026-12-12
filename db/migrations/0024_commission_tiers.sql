-- 0024: Tiered commission rates.
--
-- Numbering: 0020 and 0021 are claimed by open PRs (#20, #21) and 0023 by the
-- deal workspace PR (feat/deal-fields-history). The runner keys the ledger on
-- the file name and applies unrecorded files in sort order whenever they
-- appear, so this file keeps 0024 whichever order those merge in, and must
-- never be renamed once it has run.
--
-- A plan may carry tiers: [{threshold_pct, rate_pct}], ascending by
-- threshold. When a deal is won, the owner's quarter attainment (won amount /
-- sales target) picks the rate of the highest tier whose threshold it has
-- reached; with no tiers, no comparable target, or no tier reached, the plan's
-- flat rate_pct applies. Validation (unique thresholds 0-1000, rates 0-100,
-- sorted) is in store.planFields; the column check only guards the shape.
--
-- Each accrual records the tier threshold that applied (NULL = flat rate) and
-- the attainment it was computed from (NULL = not computed: the plan has no
-- tiers or there was no comparable target), so the UI can say why a rate
-- applied.
--
-- Safe to run twice: the runner re-applies a recorded body when its checksum
-- changes.

ALTER TABLE crm_commission_plans ADD COLUMN IF NOT EXISTS tiers JSONB NOT NULL DEFAULT '[]'::jsonb;

-- Drop-and-add rather than a pg_constraint name lookup, which can match a
-- same-named constraint in another schema on the shared database.
ALTER TABLE crm_commission_plans DROP CONSTRAINT IF EXISTS crm_commission_plans_tiers_array_chk;
ALTER TABLE crm_commission_plans ADD CONSTRAINT crm_commission_plans_tiers_array_chk
    CHECK (jsonb_typeof(tiers) = 'array');

ALTER TABLE crm_commissions ADD COLUMN IF NOT EXISTS tier_threshold_pct NUMERIC(9, 4);
ALTER TABLE crm_commissions ADD COLUMN IF NOT EXISTS attainment_pct     NUMERIC(14, 4);
