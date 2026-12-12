-- Record on the plan that it was published to finance.
--
-- POST /marketing/budget/:id/publish only enqueued crm.marketing_budget.published;
-- nothing on the row said it had happened, so the UI could not show it and a
-- plan's channel amounts could be edited afterwards with finance still holding
-- the old figures. published_at is set on a successful publish; publish_ref is
-- the reference sent in the event payload (publishRef) so the two can be
-- matched. PATCHing amounts, targets or quarter of a published plan is refused
-- unless the body says "reopen": true, which clears both columns — the plan
-- must then be published again.
--
-- Idempotent: safe to re-run.
ALTER TABLE crm_budget_plans ADD COLUMN IF NOT EXISTS published_at TIMESTAMPTZ;
ALTER TABLE crm_budget_plans ADD COLUMN IF NOT EXISTS publish_ref  TEXT;
