-- gpu-jobd schema migration 008 (brief T): lease activity enforcement.
--
-- lease.last_activity_at: unix s UTC of the last evidence of work on a
-- held lease (explicit renew, a running job on the broker whose device_ids
-- intersect the lease, or real device usage at the latest probe). The
-- scheduler's lease-activity sweep auto-expires held leases whose newest
-- activity stamp is older than Options.LeaseIdleS (default 600 s; 0
-- disables). CreateLease stamps it with acquired_at.
--
-- host.load1 / host.last_load_at: the 1-minute load average from the
-- latest successful probe (NULL when the host did not report one) and its
-- unix s UTC stamp. This is the cpu_pool counterpart of the GPU VRAM
-- draw-down usage evidence.
--
-- All timestamps: Unix seconds UTC.

ALTER TABLE lease ADD COLUMN last_activity_at INTEGER;
ALTER TABLE host ADD COLUMN load1 REAL;
ALTER TABLE host ADD COLUMN last_load_at INTEGER;

UPDATE meta SET value = '008' WHERE key = 'schema_version';
