-- gpu-jobd schema migration 002
-- Watchdog & occupancy features: progress beats, per-job stall thresholds,
-- lease expiry. requirements.allow_foreign lives in the job.requirements
-- JSON (no column change).
-- All timestamps: Unix seconds UTC.

-- job: heartbeat bookkeeping
ALTER TABLE job ADD COLUMN last_beat_at INTEGER;
ALTER TABLE job ADD COLUMN stall_after_s INTEGER;

-- lease: TTL so dead holders self-release
ALTER TABLE lease ADD COLUMN expires_at INTEGER;

CREATE INDEX idx_job_beat ON job(last_beat_at) WHERE last_beat_at IS NOT NULL;
CREATE INDEX idx_lease_expiry ON lease(expires_at) WHERE state = 'held' AND expires_at IS NOT NULL;

UPDATE meta SET value = '002' WHERE key = 'schema_version';
