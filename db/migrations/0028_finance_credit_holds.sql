-- 0028: Finance credit holds, mirrored from Finance's events (decision C1).
--
-- Finance owns customers and decides when one is on credit hold. Finance
-- publishes finance.customer.credit_hold / finance.customer.credit_released;
-- CRM keeps the latest state per Finance customer code here and, when
-- FINANCE_CREDIT_HOLD_ENABLED is on, refuses NEW orders for a held customer.
-- `episode` is Finance's hold/release cycle counter (the last part of the
-- event id), so a late or repeated event can never undo a newer one.
--
-- Additive and re-runnable.

CREATE TABLE IF NOT EXISTS crm_finance_credit_holds (
    customer_code  TEXT PRIMARY KEY,
    customer_name  TEXT        NOT NULL DEFAULT '',
    on_hold        BOOLEAN     NOT NULL DEFAULT FALSE,
    reason         TEXT        NOT NULL DEFAULT '',
    held_by        TEXT        NOT NULL DEFAULT '',
    held_at        TIMESTAMPTZ,
    released_by    TEXT        NOT NULL DEFAULT '',
    released_at    TIMESTAMPTZ,
    episode        INTEGER     NOT NULL DEFAULT 0,
    last_event_id  TEXT        NOT NULL DEFAULT '',
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS crm_finance_credit_holds_on_hold_idx
    ON crm_finance_credit_holds (customer_code) WHERE on_hold;
