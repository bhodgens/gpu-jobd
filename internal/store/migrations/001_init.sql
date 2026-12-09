-- gpu-jobd schema migration 001
-- Source of truth: docs/data-model.md
-- All timestamps: Unix seconds UTC (INTEGER). All ids: internal INTEGER
-- AUTOINCREMENT; external identifiers are the host name and device id string.

PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;

-- ---------------------------------------------------------------- host
CREATE TABLE host (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    name             TEXT    NOT NULL UNIQUE,          -- 'gpu-box-1', 'gpu-box-2'
    ssh_target       TEXT    NOT NULL,                 -- user@host or ssh alias
    ssh_port         INTEGER NOT NULL DEFAULT 22,
    tags             TEXT    NOT NULL DEFAULT '[]',    -- JSON array of strings
    probe_interval_s INTEGER NOT NULL DEFAULT 60,
    state            TEXT    NOT NULL DEFAULT 'unreachable'
                     CHECK (state IN ('up','unreachable','draining','retired')),
    last_probe_at    INTEGER,                          -- NULL = never probed
    created_at       INTEGER NOT NULL
);

-- ---------------------------------------------------------------- device
CREATE TABLE device (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    host_id          INTEGER NOT NULL REFERENCES host(id),
    device_key       TEXT    NOT NULL,                 -- 'gpu0', 'cpu' (unique per host)
    -- external identifier, e.g. 'gpu-box-1:gpu0'
    ext_id           TEXT    NOT NULL UNIQUE GENERATED ALWAYS AS
                     (host_ref || ':' || device_key) VIRTUAL,
    host_ref         TEXT    NOT NULL,                 -- host name, denormalized for ext_id
    kind             TEXT    NOT NULL CHECK (kind IN ('gpu','cpu_pool')),
    model            TEXT    NOT NULL DEFAULT '',      -- 'V100', 'RTX 3060'
    runtime          TEXT    NOT NULL DEFAULT 'none'
                     CHECK (runtime IN ('cuda','rocm','metal','none')),
    vram_total_mb    INTEGER,                          -- gpu only
    vram_free_mb     INTEGER,                          -- gpu only, latest probe
    cpu_cores        INTEGER,                          -- cpu_pool only
    mem_total_mb     INTEGER,                          -- cpu_pool only
    tags             TEXT    NOT NULL DEFAULT '[]',
    max_concurrent   INTEGER NOT NULL DEFAULT 1,       -- exclusivity (data-model: constraints)
    fenced           INTEGER NOT NULL DEFAULT 0,       -- fence flag; fences table holds detail
    state            TEXT    NOT NULL DEFAULT 'unknown'
                     CHECK (state IN ('ok','unknown','error')),
    last_seen_pid_summary TEXT   NOT NULL DEFAULT '',   -- foreign processes seen by probe
    UNIQUE (host_id, device_key)
);

CREATE INDEX idx_device_host ON device(host_id);
CREATE INDEX idx_device_fenced ON device(fenced) WHERE fenced = 1;

-- ---------------------------------------------------------------- job
CREATE TABLE job (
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
    depends_on       INTEGER REFERENCES job(id),       -- terminal-state gate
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
    created_at       INTEGER NOT NULL
);

-- FIFO + status scans
CREATE INDEX idx_job_queue_state ON job(queue, state, queued_at, id);
CREATE INDEX idx_job_depends ON job(depends_on) WHERE depends_on IS NOT NULL;
CREATE INDEX idx_job_signature ON job(signature) WHERE signature != '';
CREATE INDEX idx_job_not_before ON job(not_before) WHERE not_before IS NOT NULL;
CREATE INDEX idx_job_idem ON job(idempotency_key) WHERE idempotency_key IS NOT NULL;

-- ---------------------------------------------------------------- lease
-- Standalone holds (inference-server slots). Running jobs hold their devices
-- implicitly via job.state IN ('admitted','running') + job.device_ids.
CREATE TABLE lease (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    holder        TEXT    NOT NULL,                  -- job ref or agent session id
    device_ids    TEXT    NOT NULL,                  -- JSON array of device ext_ids
    tags          TEXT    NOT NULL DEFAULT '[]',     -- 'interruptible' marks preemptible
    acquired_at   INTEGER NOT NULL,
    released_at   INTEGER,
    state         TEXT    NOT NULL DEFAULT 'held'
                  CHECK (state IN ('held','released','revoked','expired'))
);

CREATE INDEX idx_lease_active ON lease(state) WHERE state = 'held';

-- ---------------------------------------------------------------- event
CREATE TABLE event (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    ts         INTEGER NOT NULL,
    actor      TEXT    NOT NULL DEFAULT 'system',
    type       TEXT    NOT NULL CHECK (type IN
               ('job_submitted','job_admitted','job_started','job_ended',
                'job_reordered','preempt_requested','lease_revoked',
                'probe_result','store_decision','fence_set','fence_cleared')),
    entity_type TEXT   NOT NULL,                    -- 'job','device','host','lease'
    entity_id  INTEGER,
    detail     TEXT    NOT NULL DEFAULT '{}'        -- JSON payload
);

CREATE INDEX idx_event_entity ON event(entity_type, entity_id, id);
CREATE INDEX idx_event_type_ts ON event(type, ts);

-- ---------------------------------------------------------------- fence
CREATE TABLE fence (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    device_ids TEXT    NOT NULL,                  -- JSON array of device ext_ids
    reason     TEXT    NOT NULL,
    actor      TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    until      INTEGER,                            -- NULL = manual clear
    cleared_at INTEGER,
    state      TEXT    NOT NULL DEFAULT 'active'
               CHECK (state IN ('active','cleared'))
);

CREATE INDEX idx_fence_active ON fence(state) WHERE state = 'active';

-- ---------------------------------------------------------------- duration history
-- For ETA medians; one row per completed job with a signature.
CREATE TABLE duration_sample (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    signature     TEXT    NOT NULL,
    duration_s    INTEGER NOT NULL,
    job_id        INTEGER REFERENCES job(id),
    completed_at  INTEGER NOT NULL
);

CREATE INDEX idx_duration_signature ON duration_sample(signature);

-- ---------------------------------------------------------------- meta
CREATE TABLE meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
INSERT INTO meta (key, value) VALUES ('schema_version', '001');
