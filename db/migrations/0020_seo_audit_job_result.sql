-- 0020: Real SEO audit results.
--
-- The audit used to be a stub that always "completed" with a fixed score, so
-- the job row only needed score + findings. A real audit can fail (the host
-- does not resolve, the URL is refused by the SSRF guard, the fetch times
-- out) and produces more than a findings list: the final URL, redirect chain,
-- timings and the target-keyword check. Those go in `report`; a failure's
-- user-facing reason goes in `error`.

ALTER TABLE crm_seo_audit_jobs
  ADD COLUMN IF NOT EXISTS keyword TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS error   TEXT,
  ADD COLUMN IF NOT EXISTS report  JSONB;
