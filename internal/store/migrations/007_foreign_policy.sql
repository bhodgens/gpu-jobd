-- gpu-jobd schema migration 007
-- foreign_policy (block|fit|ignore) + fit_margin_mb on job (frozen contract
-- fp-contract.md): the allow_foreign boolean becomes a three-way policy.
--   block  (default): fresh foreign occupancy refuses the card (old default)
--   fit             : the card may host the job DESPITE foreign occupancy if
--                     live vram_free_mb - fit_margin_mb >= vram_each_mb
--                     (probe must still be fresh; fail-safe unchanged)
--   ignore          : foreign occupancy is skipped entirely (old allow_foreign)
-- Legacy mapping (documented in store doc + api): allow_foreign=true maps to
-- 'ignore' when foreign_policy is absent at submit time.
--
-- fit_margin_mb is a plain ALTER ADD COLUMN. foreign_policy carries a CHECK,
-- which SQLite cannot add via ALTER: rebuild the job table the documented
-- 12-step way (CREATE new + copy + DROP + RENAME), preserving rows and ids.
-- FK enforcement is switched OFF around the rebuild (a plain ALTER cannot be
-- used for the CHECK anyway): duration_sample.job_id and job.depends_on
-- reference job(id), and with ids preserved the references resolve to the
-- rebuilt table unchanged once it is renamed back. The job table's indexes
-- (001) are recreated after the rename.

PRAGMA foreign_keys = OFF;

CREATE TABLE job_new (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    idempotency_key  TEXT    UNIQUE,                   -- NULL = no dedupe
    queue            TEXT    NOT NULL DEFAULT 'gpu',
    -- requirements (JSON: gpus, vram_each_mb, mem_mb, cpus, tags, host_pin)
    requirements     TEXT    NOT NULL DEFAULT '{}',
    command          TEXT    NOT NULL,                 -- argv JSON array or shell string
    is_shell         INTEGER NOT NULL DEFAULT 0,
    submitter        TEXT    NOT NULL,
    priority         TEXT    NOT NULL DEFAULT 'normal'
                     CHECK (priority IN ('low','normal','high')),
    est_duration_s   INTEGER,                          -- NULL = no user estimate
    signature        TEXT    NOT NULL DEFAULT '',      -- normalized cmd fingerprint (ETA history)
    not_before       INTEGER,                          -- UTC; gate on start time
    depends_on       INTEGER REFERENCES job_new(id),   -- terminal-state gate
    may_preempt_tags TEXT    NOT NULL DEFAULT '[]',    -- JSON array: tags this job may preempt
    deadline_s       INTEGER,                          -- soft limit; expiry -> timed_out
    state            TEXT    NOT NULL DEFAULT 'queued'
                     CHECK (state IN ('queued','admitted','running','done',
                                      'failed','canceled','preempted','timed_out')),
    host_id          INTEGER REFERENCES host(id),      -- filled at admission
    -- placement (JSON array of device ids)
    device_ids       TEXT    NOT NULL DEFAULT '[]',
    remote_pid       INTEGER,
    log_path         TEXT    NOT NULL DEFAULT '',
    exit_code        INTEGER,
    started_at       INTEGER,
    ended_at         INTEGER,
    queued_at        INTEGER NOT NULL,                 -- FIFO order: position = queued_at, id
    created_at       INTEGER NOT NULL,
    -- watchdog (002)
    last_beat_at     INTEGER,
    stall_after_s    INTEGER,
    -- notify webhook (005)
    notify_url       TEXT    NOT NULL DEFAULT '',
    notify_state     TEXT    NOT NULL DEFAULT 'none'
                     CHECK (notify_state IN ('none','pending','sent','failed')),
    -- orphan cleanup (006)
    cleanup_orphans  INTEGER NOT NULL DEFAULT 0,
    -- foreign occupancy policy (007)
    foreign_policy   TEXT    NOT NULL DEFAULT 'block'
                     CHECK (foreign_policy IN ('block','fit','ignore')),
    fit_margin_mb    INTEGER NOT NULL DEFAULT 2048
);

INSERT INTO job_new (id, idempotency_key, queue, requirements, command, is_shell,
    submitter, priority, est_duration_s, signature, not_before, depends_on,
    may_preempt_tags, deadline_s, state, host_id, device_ids, remote_pid,
    log_path, exit_code, started_at, ended_at, queued_at, created_at,
    last_beat_at, stall_after_s, notify_url, notify_state, cleanup_orphans)
    SELECT id, idempotency_key, queue, requirements, command, is_shell,
    submitter, priority, est_duration_s, signature, not_before, depends_on,
    may_preempt_tags, deadline_s, state, host_id, device_ids, remote_pid,
    log_path, exit_code, started_at, ended_at, queued_at, created_at,
    last_beat_at, stall_after_s, notify_url, notify_state, cleanup_orphans
    FROM job;

DROP TABLE job;
ALTER TABLE job_new RENAME TO job;

-- FIFO + status scans (mirrors of the 001 index set)
CREATE INDEX idx_job_queue_state ON job(queue, state, queued_at, id);
CREATE INDEX idx_job_depends ON job(depends_on) WHERE depends_on IS NOT NULL;
CREATE INDEX idx_job_signature ON job(signature) WHERE signature != '';
CREATE INDEX idx_job_not_before ON job(not_before) WHERE not_before IS NOT NULL;
CREATE INDEX idx_job_idem ON job(idempotency_key) WHERE idempotency_key IS NOT NULL;
-- Indexes later migrations added to job, dropped with the old table:
CREATE INDEX idx_job_beat ON job(last_beat_at) WHERE last_beat_at IS NOT NULL;         -- 002
CREATE INDEX idx_job_notify_pending ON job(notify_state) WHERE notify_state = 'pending'; -- 005

PRAGMA foreign_keys = ON;

UPDATE meta SET value = '007' WHERE key = 'schema_version';
