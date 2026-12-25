-- 0029: Finance credit holds are kept per (customer, source).
--
-- Finance now has two reasons to hold a customer — `dunning` (overdue
-- invoices, manual collections holds) and `credit_limit` (over its limit) — and
-- lifting one never lifts the other. Each event carries `source`; this table
-- therefore holds one row per (customer_code, source), and a customer is blocked
-- while any row is on hold. `episode` stays Finance's per-customer counter
-- (one counter across both sources), so the highest episode on a customer's rows
-- is the last event seen for that customer.
--
-- Every row that exists today came from a dunning hold, so it takes source
-- `dunning` (the column default). Additive and re-runnable.

ALTER TABLE crm_finance_credit_holds
    ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'dunning';

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_index
                    WHERE indrelid = 'crm_finance_credit_holds'::regclass
                      AND indisprimary AND indnatts = 2) THEN
        ALTER TABLE crm_finance_credit_holds DROP CONSTRAINT IF EXISTS crm_finance_credit_holds_pkey;
        ALTER TABLE crm_finance_credit_holds ADD PRIMARY KEY (customer_code, source);
    END IF;
END
$$;
