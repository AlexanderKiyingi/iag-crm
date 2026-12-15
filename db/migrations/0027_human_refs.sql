-- Human references instead of uuids on screen.
--
-- 1. Quotes. Until the QT-#### numbering (store.nextQuoteRef), a quote saved
--    without a number took its own uuid as `ref`, and the frontend showed that
--    uuid as the quote number. Renumber those rows QT-#### in the order they
--    were created, after the highest QT number already issued. Other services
--    carry quote_id next to ref, so links are by id and survive this.
WITH base AS (
    SELECT COALESCE(MAX(NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int), 0) AS n
    FROM crm_quotes
    WHERE ref ~* '^QT-[0-9]+$'
), todo AS (
    SELECT id, row_number() OVER (ORDER BY created_at, id) AS rn
    FROM crm_quotes
    WHERE ref = '' OR ref ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
)
UPDATE crm_quotes q
SET ref = 'QT-' || lpad((base.n + todo.rn)::text, 4, '0'),
    updated_at = NOW()
FROM todo, base
WHERE q.id = todo.id;

-- 2. Cases (crm_tickets) had no number at all, so the Cases page and its CSV
--    export showed the uuid. Give every case a CASE-#### number, oldest first;
--    store.CreateTicket mints the next one.
ALTER TABLE crm_tickets ADD COLUMN IF NOT EXISTS ref TEXT;

WITH base AS (
    SELECT COALESCE(MAX(NULLIF(regexp_replace(ref, '[^0-9]', '', 'g'), '')::int), 0) AS n
    FROM crm_tickets
    WHERE ref ~* '^CASE-[0-9]+$'
), todo AS (
    SELECT id, row_number() OVER (ORDER BY created_at, id) AS rn
    FROM crm_tickets
    WHERE ref IS NULL OR ref = ''
)
UPDATE crm_tickets t
SET ref = 'CASE-' || lpad((base.n + todo.rn)::text, 4, '0')
FROM todo, base
WHERE t.id = todo.id;

CREATE UNIQUE INDEX IF NOT EXISTS crm_tickets_ref_key ON crm_tickets (ref);
