-- Settings → Sales setup.
--
-- 1. Pipeline stage defaults. The stage keys stay the service's own fixed
--    vocabulary (models.DealStages): queries, forecasts and won/lost handling
--    key on them. What an administrator may change is an open stage's display
--    label and the win probability a deal takes when it moves into that stage.
--    No row means the built-in default (store.builtinStages). Won (100) and
--    lost (0) are not configurable.
CREATE TABLE IF NOT EXISTS crm_stage_settings (
    stage       TEXT PRIMARY KEY,
    label       TEXT NOT NULL DEFAULT '',
    probability INT  NOT NULL CHECK (probability BETWEEN 0 AND 100),
    updated_by  TEXT NOT NULL DEFAULT '',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. Custom fields on customers. Deals, contacts and leads have carried
--    `attrs` since 0008; accounts had nowhere to keep an administrator's
--    custom field values.
ALTER TABLE crm_accounts ADD COLUMN IF NOT EXISTS attrs JSONB NOT NULL DEFAULT '{}'::jsonb;
