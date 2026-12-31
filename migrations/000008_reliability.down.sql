CREATE INDEX IF NOT EXISTS idx_api_keys_key_hash ON api_keys(key_hash) WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_job_dependencies_parent ON job_dependencies(parent_job_id);
CREATE INDEX IF NOT EXISTS idx_jobs_state ON jobs(state);
CREATE INDEX IF NOT EXISTS idx_jobs_owner_key_id ON jobs(owner_key_id);
DROP INDEX IF EXISTS idx_jobs_owner_state_created;
DROP INDEX IF EXISTS idx_jobs_running_lease;
ALTER TABLE jobs DROP COLUMN IF EXISTS lease_expires_at;
ALTER TABLE jobs
    ALTER COLUMN created_at   TYPE TIMESTAMP USING created_at   AT TIME ZONE 'UTC',
    ALTER COLUMN scheduled_at TYPE TIMESTAMP USING scheduled_at AT TIME ZONE 'UTC',
    ALTER COLUMN started_at   TYPE TIMESTAMP USING started_at   AT TIME ZONE 'UTC',
    ALTER COLUMN completed_at TYPE TIMESTAMP USING completed_at AT TIME ZONE 'UTC';
