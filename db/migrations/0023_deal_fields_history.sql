-- 0023: Deal workspace fields, deal change history, notification preferences.
--
-- Numbering: 0020, 0021 and 0022 are claimed by open PRs (#20 feat/real-seo-
-- audit-and-retention, #21 fix/deal-pipeline-marketing-edits, #22
-- feat/commissions). The runner keys the ledger on the file name and applies
-- unrecorded files in sort order whenever they appear, so this file keeps 0023
-- whichever order those merge in, and must never be renamed once it has run.
--
-- Safe to run twice: the runner re-applies a recorded body when its checksum
-- changes, so every statement is idempotent.

-- Deal fields -----------------------------------------------------------------
--
-- forecast_category NULL means "never chosen": the API derives the effective
-- category from stage and probability (store.deriveForecastCategory) and
-- reports forecast_category_set = false.
--
-- line_items is the deal's product breakdown. Each element carries a total the
-- server computed; when the array is non-empty, crm_deals.amount is the sum of
-- those totals.
ALTER TABLE crm_deals ADD COLUMN IF NOT EXISTS next_step         TEXT;
ALTER TABLE crm_deals ADD COLUMN IF NOT EXISTS next_step_due     DATE;
ALTER TABLE crm_deals ADD COLUMN IF NOT EXISTS forecast_category TEXT;
ALTER TABLE crm_deals ADD COLUMN IF NOT EXISTS lost_reason       TEXT;
ALTER TABLE crm_deals ADD COLUMN IF NOT EXISTS line_items        JSONB NOT NULL DEFAULT '[]'::jsonb;

-- Drop-and-add rather than a pg_constraint name lookup: a name-only lookup on
-- the shared database can match another schema's constraint and skip ours.
ALTER TABLE crm_deals DROP CONSTRAINT IF EXISTS crm_deals_forecast_category_chk;
ALTER TABLE crm_deals ADD CONSTRAINT crm_deals_forecast_category_chk
    CHECK (forecast_category IS NULL
           OR forecast_category IN ('pipeline', 'best_case', 'commit', 'closed', 'omitted'));

ALTER TABLE crm_deals DROP CONSTRAINT IF EXISTS crm_deals_line_items_array_chk;
ALTER TABLE crm_deals ADD CONSTRAINT crm_deals_line_items_array_chk
    CHECK (jsonb_typeof(line_items) = 'array');

-- A deal stored as won before PATCH stamped won_at, or created already won
-- (CreateDeal never set it), has no close timestamp. 0012 backfilled the same
-- gap once; repeat it for rows written since, and do the same for lost.
UPDATE crm_deals SET won_at  = updated_at WHERE stage = 'won'  AND won_at  IS NULL;
UPDATE crm_deals SET lost_at = updated_at WHERE stage = 'lost' AND lost_at IS NULL;

CREATE INDEX IF NOT EXISTS crm_deals_close_date_idx ON crm_deals (close_date);

-- Deal change history ---------------------------------------------------------
--
-- One row per changed field per write, written in the same transaction as the
-- write (store.trackDealWrite). Tracked fields: stage, amount, currency,
-- close_date, probability, forecast_category (the effective value) and owner.
-- from_value / to_value are JSON so numbers stay numbers; dates are
-- "YYYY-MM-DD" strings; NULL in from_value means "no previous value" (the
-- create row). The slippage report replays these rows.
--
-- Deals that existed before this migration have no history until their first
-- edit; the slippage report reconstructs their earlier state from current
-- values (see store/deal_slippage.go).
CREATE TABLE IF NOT EXISTS crm_deal_history (
    id          UUID PRIMARY KEY,
    deal_id     UUID NOT NULL REFERENCES crm_deals (id) ON DELETE CASCADE,
    field       TEXT NOT NULL,
    from_value  JSONB,
    to_value    JSONB,
    changed_by  TEXT NOT NULL DEFAULT '',
    changed_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS crm_deal_history_deal_idx
    ON crm_deal_history (deal_id, changed_at DESC);
CREATE INDEX IF NOT EXISTS crm_deal_history_field_idx
    ON crm_deal_history (field, changed_at);

-- Notification preferences ------------------------------------------------------
--
-- One row per user. user_key is the caller's lower-cased token email (the
-- identity crm_deals.owner holds), or "sub:<subject>" for a token with no
-- email. prefs holds the events map as last saved by PUT; the API fills the
-- defaults (in_app true, email false) for any event or channel missing from it.
CREATE TABLE IF NOT EXISTS crm_notification_preferences (
    user_key    TEXT PRIMARY KEY,
    prefs       JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
