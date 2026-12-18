-- Readable numbers for deals, leads and tickets.
--
-- Screens and exports showed these records by their uuid or a built label.
-- Each now carries a business number in the same style as quotes (QT-0001):
-- DL-0001 for deals, LD-0001 for leads, TK-0001 for tickets. The service mints
-- the next number on create (store.nextRef: max+1 per prefix, retried on a
-- clash with the UNIQUE index below); a number sent by a client is ignored.
--
-- Additive and safe to run twice (the migrator re-applies a body whose
-- checksum changed): ADD COLUMN IF NOT EXISTS, partial unique indexes
-- IF NOT EXISTS, and the backfill only numbers rows that have no number,
-- continuing after the highest number already taken.

ALTER TABLE crm_deals   ADD COLUMN IF NOT EXISTS ref TEXT;
ALTER TABLE crm_leads   ADD COLUMN IF NOT EXISTS ref TEXT;
ALTER TABLE crm_tickets ADD COLUMN IF NOT EXISTS ref TEXT;

CREATE UNIQUE INDEX IF NOT EXISTS crm_deals_ref_key   ON crm_deals   (ref) WHERE ref IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS crm_leads_ref_key   ON crm_leads   (ref) WHERE ref IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS crm_tickets_ref_key ON crm_tickets (ref) WHERE ref IS NOT NULL;

-- Backfill existing rows in creation order (created_at, then id).
WITH base AS (
    SELECT COALESCE(MAX(NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int), 0) AS n
      FROM crm_deals WHERE ref ~* '^DL-[0-9]+$'
), numbered AS (
    SELECT id, (SELECT n FROM base) + row_number() OVER (ORDER BY created_at, id) AS seq
      FROM crm_deals WHERE ref IS NULL
)
UPDATE crm_deals t
   SET ref = 'DL-' || lpad(numbered.seq::text, GREATEST(4, length(numbered.seq::text)), '0')
  FROM numbered
 WHERE t.id = numbered.id;

WITH base AS (
    SELECT COALESCE(MAX(NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int), 0) AS n
      FROM crm_leads WHERE ref ~* '^LD-[0-9]+$'
), numbered AS (
    SELECT id, (SELECT n FROM base) + row_number() OVER (ORDER BY created_at, id) AS seq
      FROM crm_leads WHERE ref IS NULL
)
UPDATE crm_leads t
   SET ref = 'LD-' || lpad(numbered.seq::text, GREATEST(4, length(numbered.seq::text)), '0')
  FROM numbered
 WHERE t.id = numbered.id;

WITH base AS (
    SELECT COALESCE(MAX(NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int), 0) AS n
      FROM crm_tickets WHERE ref ~* '^TK-[0-9]+$'
), numbered AS (
    SELECT id, (SELECT n FROM base) + row_number() OVER (ORDER BY created_at, id) AS seq
      FROM crm_tickets WHERE ref IS NULL
)
UPDATE crm_tickets t
   SET ref = 'TK-' || lpad(numbered.seq::text, GREATEST(4, length(numbered.seq::text)), '0')
  FROM numbered
 WHERE t.id = numbered.id;
