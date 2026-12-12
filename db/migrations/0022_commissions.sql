-- 0022: Sales commissions — plans and per-deal accruals.
--
-- Numbering: 0020 and 0021 are claimed by open PRs (feat/real-seo-audit-and-
-- retention, fix/deal-pipeline-marketing-edits). The runner keys the ledger on
-- the file name and applies in sort order, so this file must not be renamed to
-- fill a gap once it has run anywhere.
--
-- A plan is a flat percentage of the deal amount. owner_id NULL means the plan
-- applies to every owner; currency NULL means it applies to deals in any
-- currency. owner_id holds the same value crm_deals.owner does (the rep's
-- email), because that is the only owner identity the CRM stores.
--
-- An accrual is written when a deal becomes won and snapshots everything it was
-- computed from (deal name/amount/currency, plan name, rate), so a later edit of
-- the plan or the deal does not silently restate a commission already approved
-- or paid. Amounts are in the deal's currency and are never converted.
--
-- Lifecycle: accrued -> approved -> paid; accrued|approved -> reversed when the
-- deal is reopened, lost or deleted. Paid rows are never reversed by the system.
--
-- Idempotency: at most one non-reversed accrual per deal (partial unique index).
-- A reversed row stays as history; re-winning the deal writes a fresh accrual.
--
-- Safe to run twice: the runner re-applies a recorded body when its checksum
-- changes.

CREATE TABLE IF NOT EXISTS crm_commission_plans (
    id              UUID PRIMARY KEY,
    name            TEXT NOT NULL,
    rate_pct        NUMERIC(7, 4) NOT NULL CHECK (rate_pct >= 0 AND rate_pct <= 100),
    owner_id        TEXT,
    currency        TEXT,
    effective_from  DATE NOT NULL,
    effective_to    DATE,
    active          BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT crm_commission_plans_window_chk
        CHECK (effective_to IS NULL OR effective_to >= effective_from)
);

CREATE INDEX IF NOT EXISTS crm_commission_plans_owner_idx
    ON crm_commission_plans (lower(owner_id)) WHERE active;

CREATE TABLE IF NOT EXISTS crm_commissions (
    id            UUID PRIMARY KEY,
    -- SET NULL keeps a paid accrual (and its snapshot) when the deal row is
    -- deleted; the store reverses unpaid accruals before deleting the deal.
    deal_id       UUID REFERENCES crm_deals (id) ON DELETE SET NULL,
    deal_name     TEXT NOT NULL DEFAULT '',
    account_name  TEXT NOT NULL DEFAULT '',
    owner_id      TEXT NOT NULL,
    -- No FK: DELETE /commission-plans/:id answers 409 while accruals reference
    -- the plan, and plan_name is snapshotted regardless.
    plan_id       UUID,
    plan_name     TEXT NOT NULL DEFAULT '',
    deal_amount   NUMERIC(18, 2) NOT NULL,
    currency      TEXT NOT NULL,
    rate_pct      NUMERIC(7, 4) NOT NULL,
    amount        NUMERIC(18, 2) NOT NULL,
    status        TEXT NOT NULL DEFAULT 'accrued'
                  CHECK (status IN ('accrued', 'approved', 'paid', 'reversed')),
    won_at        TIMESTAMPTZ NOT NULL,
    approved_at   TIMESTAMPTZ,
    approved_by   TEXT,
    paid_at       TIMESTAMPTZ,
    payout_ref    TEXT,
    reversed_at   TIMESTAMPTZ,
    reason        TEXT,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One live accrual per deal. ON CONFLICT in the store names this predicate.
CREATE UNIQUE INDEX IF NOT EXISTS crm_commissions_live_deal_uidx
    ON crm_commissions (deal_id) WHERE status <> 'reversed';

CREATE INDEX IF NOT EXISTS crm_commissions_won_at_idx ON crm_commissions (won_at);
CREATE INDEX IF NOT EXISTS crm_commissions_owner_idx ON crm_commissions (owner_id);
CREATE INDEX IF NOT EXISTS crm_commissions_plan_idx ON crm_commissions (plan_id);

COMMENT ON TABLE crm_commission_plans IS
 'Commission plans: flat rate_pct of won deal amount; owner_id/currency NULL = any';
COMMENT ON TABLE crm_commissions IS
 'Commission accruals, one live row per won deal; accrued -> approved -> paid, or reversed';
