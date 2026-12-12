-- 0025: Real export files.
--
-- Numbering: 0020, 0021, 0023 and 0024 are claimed by open PRs. The runner keys
-- the ledger on the file name and applies in sort order, so this file must not
-- be renamed to fill a gap once it has run anywhere.
--
-- Until now an export job was marked completed two seconds after it was queued,
-- with result_url '/exports/<id>.zip' — a path nothing served, for a file that
-- was never written. (In practice the insert itself failed: 0011 made
-- crm_export_jobs.id a uuid and the handler minted 'EXP-xxxxxxxx' ids, and the
-- error was discarded.)
--
-- The service now builds the file (CSV per entity, zipped when there is more
-- than one) from the caller's owner-scoped records and stores it here. Railway
-- gives the service no persistent disk, so the bytes live in Postgres, in a
-- table of their own so that listing or polling jobs never drags them along.
--
--   requested_by  who asked for it; only they may download it. The JWT subject,
--                 or the email when a token carries no subject.
--   error         why a failed job failed, shown to the user.
--   row_counts    rows written per entity, e.g. {"deals": 12, "accounts": 4}.
--
-- The CHECK is a backstop: the generator stops at 20 MiB and fails the job
-- with a message, so the constraint should never be what rejects a file.
-- Files are deleted seven days after they are made (the generator purges
-- them when it writes a new one); the job row stays as the record.
--
-- Safe to run twice: the runner re-applies a recorded body when its checksum
-- changes.

ALTER TABLE crm_export_jobs ADD COLUMN IF NOT EXISTS requested_by TEXT NOT NULL DEFAULT '';
ALTER TABLE crm_export_jobs ADD COLUMN IF NOT EXISTS error        TEXT;
ALTER TABLE crm_export_jobs ADD COLUMN IF NOT EXISTS row_counts   JSONB;

CREATE INDEX IF NOT EXISTS crm_export_jobs_requested_by_idx
    ON crm_export_jobs (requested_by, created_at DESC);

CREATE TABLE IF NOT EXISTS crm_export_files (
    job_id       UUID PRIMARY KEY REFERENCES crm_export_jobs (id) ON DELETE CASCADE,
    filename     TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size_bytes   INT  NOT NULL,
    content      BYTEA NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT crm_export_files_size_cap CHECK (octet_length(content) <= 26214400)
);

CREATE INDEX IF NOT EXISTS crm_export_files_created_at_idx ON crm_export_files (created_at);
