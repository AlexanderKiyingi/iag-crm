-- Readable record numbers for addresses and screens.
--
-- Links used to carry the record's uuid (/crm?view=opportunities&id=<uuid>).
-- Deals, leads, contacts, activities and sequences (journeys) now get a
-- number (DEAL-0001, LEAD-0001, CON-0001, ACT-0001, SEQ-0001) the frontend
-- puts in links instead. Accounts are left alone: they already carry their
-- party code (CUS-0001, 0019), which the app assigns on save, and a merge
-- fills a code-less survivor from its duplicate (store.MergeAccounts), which
-- numbering every account here would silently stop.
-- GET /v1/resolve turns a number back into the record, under the same
-- per-rep check as opening it. The uuid stays the key everywhere else.

ALTER TABLE crm_deals      ADD COLUMN IF NOT EXISTS code TEXT;
ALTER TABLE crm_leads      ADD COLUMN IF NOT EXISTS code TEXT;
ALTER TABLE crm_contacts   ADD COLUMN IF NOT EXISTS code TEXT;
ALTER TABLE crm_activities ADD COLUMN IF NOT EXISTS code TEXT;
ALTER TABLE crm_journeys   ADD COLUMN IF NOT EXISTS code TEXT;

-- Fill a blank code with the next PREFIX-#### for that table. The advisory
-- lock serialises numbering per table, so two inserts at once never mint the
-- same number; a code the caller supplied is kept. The highest number counts
-- every code of the PREFIX-<digits> form, including ones the app supplied.
CREATE OR REPLACE FUNCTION crm_assign_record_code() RETURNS trigger AS $$
DECLARE
    prefix TEXT := TG_ARGV[0];
    n BIGINT;
BEGIN
    IF NEW.code IS NOT NULL AND btrim(NEW.code) <> '' THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(hashtext('crm_record_code:' || TG_TABLE_NAME));
    EXECUTE format(
        'SELECT COALESCE(MAX(substring(code from %L)::bigint), 0) FROM %I.%I WHERE code ~ %L',
        '^' || prefix || '-([0-9]{1,15})$', TG_TABLE_SCHEMA, TG_TABLE_NAME, '^' || prefix || '-[0-9]{1,15}$'
    ) INTO n;
    NEW.code := prefix || '-' || lpad((n + 1)::text, 4, '0');
    RETURN NEW;
END
$$ LANGUAGE plpgsql;

-- Backfill, oldest first, after the highest number already present.
DO $$
DECLARE
    t RECORD;
BEGIN
    FOR t IN SELECT * FROM (VALUES
        ('crm_deals', 'DEAL'), ('crm_leads', 'LEAD'),
        ('crm_contacts', 'CON'), ('crm_activities', 'ACT'), ('crm_journeys', 'SEQ')
    ) AS v(tbl, prefix) LOOP
        EXECUTE format($q$
            WITH base AS (
                SELECT COALESCE(MAX(substring(code from %1$L)::bigint), 0) AS n
                FROM %2$I WHERE code ~ %3$L
            ), todo AS (
                SELECT id, row_number() OVER (ORDER BY created_at, id) AS rn
                FROM %2$I WHERE code IS NULL OR btrim(code) = ''
            )
            UPDATE %2$I x SET code = %4$L || '-' || lpad((base.n + todo.rn)::text, 4, '0')
            FROM todo, base WHERE x.id = todo.id
        $q$, '^' || t.prefix || '-([0-9]{1,15})$', t.tbl, '^' || t.prefix || '-[0-9]{1,15}$', t.prefix);
    END LOOP;
END
$$;

CREATE UNIQUE INDEX IF NOT EXISTS crm_deals_code_key      ON crm_deals (code);
CREATE UNIQUE INDEX IF NOT EXISTS crm_leads_code_key      ON crm_leads (code);
CREATE UNIQUE INDEX IF NOT EXISTS crm_contacts_code_key   ON crm_contacts (code);
CREATE UNIQUE INDEX IF NOT EXISTS crm_activities_code_key ON crm_activities (code);
CREATE UNIQUE INDEX IF NOT EXISTS crm_journeys_code_key   ON crm_journeys (code);

DROP TRIGGER IF EXISTS crm_deals_assign_code      ON crm_deals;
DROP TRIGGER IF EXISTS crm_leads_assign_code      ON crm_leads;
DROP TRIGGER IF EXISTS crm_contacts_assign_code   ON crm_contacts;
DROP TRIGGER IF EXISTS crm_activities_assign_code ON crm_activities;
DROP TRIGGER IF EXISTS crm_journeys_assign_code   ON crm_journeys;
CREATE TRIGGER crm_deals_assign_code      BEFORE INSERT ON crm_deals      FOR EACH ROW EXECUTE FUNCTION crm_assign_record_code('DEAL');
CREATE TRIGGER crm_leads_assign_code      BEFORE INSERT ON crm_leads      FOR EACH ROW EXECUTE FUNCTION crm_assign_record_code('LEAD');
CREATE TRIGGER crm_contacts_assign_code   BEFORE INSERT ON crm_contacts   FOR EACH ROW EXECUTE FUNCTION crm_assign_record_code('CON');
CREATE TRIGGER crm_activities_assign_code BEFORE INSERT ON crm_activities FOR EACH ROW EXECUTE FUNCTION crm_assign_record_code('ACT');
CREATE TRIGGER crm_journeys_assign_code   BEFORE INSERT ON crm_journeys   FOR EACH ROW EXECUTE FUNCTION crm_assign_record_code('SEQ');
