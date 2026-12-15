-- Readable numbers for accounts that have no party code.
--
-- 0028 left accounts out: their `code` is the party code (CUS-0001) the app
-- mints on save and a merge fills a code-less survivor from its duplicate
-- (store.MergeAccounts), so numbering `code` would have stopped that fill.
-- Older and imported accounts can still have no party code, and their links
-- carried the uuid. They get a separate `ref` (ACCT-0001) used only for
-- links; the party code and the merge rule are untouched. Links prefer the
-- party code when there is one.

ALTER TABLE crm_accounts ADD COLUMN IF NOT EXISTS ref TEXT;

-- Same numbering as crm_assign_record_code (0028), for a `ref` column.
CREATE OR REPLACE FUNCTION crm_assign_record_ref() RETURNS trigger AS $$
DECLARE
    prefix TEXT := TG_ARGV[0];
    n BIGINT;
BEGIN
    IF NEW.ref IS NOT NULL AND btrim(NEW.ref) <> '' THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(hashtext('crm_record_ref:' || TG_TABLE_NAME));
    EXECUTE format(
        'SELECT COALESCE(MAX(substring(ref from %L)::bigint), 0) FROM %I.%I WHERE ref ~ %L',
        '^' || prefix || '-([0-9]{1,15})$', TG_TABLE_SCHEMA, TG_TABLE_NAME, '^' || prefix || '-[0-9]{1,15}$'
    ) INTO n;
    NEW.ref := prefix || '-' || lpad((n + 1)::text, 4, '0');
    RETURN NEW;
END
$$ LANGUAGE plpgsql;

-- Backfill every account, oldest first.
WITH todo AS (
    SELECT id, row_number() OVER (ORDER BY created_at, id) AS rn
    FROM crm_accounts WHERE ref IS NULL OR btrim(ref) = ''
), base AS (
    SELECT COALESCE(MAX(substring(ref from '^ACCT-([0-9]{1,15})$')::bigint), 0) AS n
    FROM crm_accounts WHERE ref ~ '^ACCT-[0-9]{1,15}$'
)
UPDATE crm_accounts a SET ref = 'ACCT-' || lpad((base.n + todo.rn)::text, 4, '0')
FROM todo, base WHERE a.id = todo.id;

CREATE UNIQUE INDEX IF NOT EXISTS crm_accounts_ref_key ON crm_accounts (ref);

DROP TRIGGER IF EXISTS crm_accounts_assign_ref ON crm_accounts;
CREATE TRIGGER crm_accounts_assign_ref BEFORE INSERT ON crm_accounts FOR EACH ROW EXECUTE FUNCTION crm_assign_record_ref('ACCT');
