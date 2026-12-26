-- 0030: form drafts, daily exchange rates and web push for the CRM app. All
-- three lived on the legacy Go API, which refuses a platform session.

-- A form one person saved part-way. owner is the platform user id: drafts are
-- private to whoever saved them.
CREATE TABLE IF NOT EXISTS crm_form_drafts (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    owner            TEXT NOT NULL,
    module           TEXT NOT NULL,
    entity           TEXT NOT NULL,
    source_record_id TEXT NOT NULL DEFAULT '',
    title            TEXT NOT NULL DEFAULT '',
    data             JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS crm_form_drafts_owner_idx
    ON crm_form_drafts (owner, module, entity, updated_at DESC);

-- Market rates, one row per day: units of each currency per 1 USD.
CREATE TABLE IF NOT EXISTS crm_fx_daily (
    rate_date  DATE PRIMARY KEY,
    provider   TEXT NOT NULL,
    usd_rates  JSONB NOT NULL,
    fetched_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- The key pair browsers check a push against (VAPID). One row, made on first
-- use; private_key is sealed with the integration token secret.
CREATE TABLE IF NOT EXISTS crm_push_keys (
    id          SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    public_key  TEXT NOT NULL,
    private_key TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One row per browser. The app re-registers on every visit, which refreshes
-- email, approves_quotes and updated_at.
CREATE TABLE IF NOT EXISTS crm_push_subscriptions (
    endpoint        TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL,
    email           TEXT NOT NULL DEFAULT '',
    approves_quotes BOOLEAN NOT NULL DEFAULT FALSE,
    p256dh          TEXT NOT NULL,
    auth            TEXT NOT NULL,
    user_agent      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS crm_push_subscriptions_user_idx ON crm_push_subscriptions (user_id);
CREATE INDEX IF NOT EXISTS crm_push_subscriptions_email_idx ON crm_push_subscriptions (email);

-- Follow-ups already announced. Keyed on the due time, so a moved follow-up is
-- announced again and several running copies of the service announce it once.
CREATE TABLE IF NOT EXISTS crm_push_reminders (
    kind      TEXT NOT NULL,
    record_id UUID NOT NULL,
    due_at    TIMESTAMPTZ NOT NULL,
    sent_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (kind, record_id, due_at)
);
