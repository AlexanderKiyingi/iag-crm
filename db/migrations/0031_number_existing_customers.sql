-- 0031: Give customers saved without a code the next CRM-0001, oldest first.
--
-- Not CUS-: that is the series Finance numbers its own customers in, and a CRM
-- customer is linked to a Finance one by a person, never by code. Customers that
-- already have a code keep it. The "Unassigned (legacy migration)" placeholder
-- from 0017 is not a customer and stays without one.

-- The lock CreateAccount takes for the same series.
SELECT pg_advisory_xact_lock(hashtext('crm:account-code'));

WITH last AS (
  SELECT COALESCE(MAX(substr(btrim(code), 5)::bigint), 0) AS n
  FROM crm_accounts
  WHERE btrim(code) ~* '^CRM-[0-9]{1,9}$'
), todo AS (
  SELECT id, row_number() OVER (ORDER BY created_at, id) AS pos
  FROM crm_accounts
  WHERE COALESCE(btrim(code), '') = ''
    AND id::text <> '00000000-0000-4000-8000-0000000000aa'
)
UPDATE crm_accounts a
SET code = 'CRM-' || CASE WHEN last.n + todo.pos < 10000
                          THEN lpad((last.n + todo.pos)::text, 4, '0')
                          ELSE (last.n + todo.pos)::text END
FROM todo, last
WHERE a.id = todo.id;
