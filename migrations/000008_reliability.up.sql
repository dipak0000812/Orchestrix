-- Time-zone aware timestamps, so a server outside UTC reads back what it wrote.
-- Existing values are taken to be UTC, which is what the container image writes.
ALTER TABLE jobs
    ALTER COLUMN created_at   TYPE TIMESTAMPTZ USING created_at   AT TIME ZONE 'UTC',
    ALTER COLUMN scheduled_at TYPE TIMESTAMPTZ USING scheduled_at AT TIME ZONE 'UTC',
    ALTER COLUMN started_at   TYPE TIMESTAMPTZ USING started_at   AT TIME ZONE 'UTC',
    ALTER COLUMN completed_at TYPE TIMESTAMPTZ USING completed_at AT TIME ZONE 'UTC';

-- A RUNNING job must keep renewing its lease, otherwise it is taken back.
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS lease_expires_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_jobs_running_lease
    ON jobs (lease_expires_at) WHERE state = 'RUNNING';

-- Claiming and listing are both "one owner, one state, oldest first".
CREATE INDEX IF NOT EXISTS idx_jobs_owner_state_created
    ON jobs (owner_key_id, state, created_at);

-- Each of these is already covered by another index.
DROP INDEX IF EXISTS idx_jobs_owner_key_id;
DROP INDEX IF EXISTS idx_jobs_state;
DROP INDEX IF EXISTS idx_job_dependencies_parent;
DROP INDEX IF EXISTS idx_api_keys_key_hash;
