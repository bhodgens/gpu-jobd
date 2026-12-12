-- gpu-jobd schema migration 004
-- Issue #94 (probe freshness): every device row must carry the timestamp of
-- the last successful probe so the scheduler can age foreign-occupancy
-- verdicts (fresh -> foreign_work, stale -> probe_stale) instead of blocking
-- forever on a mark no clean probe ever cleared.
--
-- The device state CHECK must also accept 'stale' (set when the owning
-- host's probe fails: occupancy/VRAM data is suspect). SQLite cannot ALTER a
-- CHECK constraint, so rebuild the table the same way 003 rebuilt event,
-- preserving rows. All timestamps: Unix seconds UTC.

CREATE TABLE device_new (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    host_id          INTEGER NOT NULL REFERENCES host(id),
    device_key       TEXT    NOT NULL,
    -- external identifier, e.g. 'gpu-box-1:gpu0'
    ext_id           TEXT    NOT NULL UNIQUE GENERATED ALWAYS AS
                     (host_ref || ':' || device_key) VIRTUAL,
    host_ref         TEXT    NOT NULL,
    kind             TEXT    NOT NULL CHECK (kind IN ('gpu','cpu_pool')),
    model            TEXT    NOT NULL DEFAULT '',
    runtime          TEXT    NOT NULL DEFAULT 'none'
                     CHECK (runtime IN ('cuda','rocm','metal','none')),
    vram_total_mb    INTEGER,
    vram_free_mb     INTEGER,
    cpu_cores        INTEGER,
    mem_total_mb     INTEGER,
    tags             TEXT    NOT NULL DEFAULT '[]',
    max_concurrent   INTEGER NOT NULL DEFAULT 1,
    fenced           INTEGER NOT NULL DEFAULT 0,
    state            TEXT    NOT NULL DEFAULT 'unknown'
                     CHECK (state IN ('ok','unknown','error','stale')),
    last_seen_pid_summary TEXT   NOT NULL DEFAULT '',
    foreign_occupied INTEGER NOT NULL DEFAULT 0,
    last_probe_at    INTEGER,                          -- NULL = never probed
    UNIQUE (host_id, device_key)
);

INSERT INTO device_new (id, host_id, device_key, host_ref, kind, model, runtime,
    vram_total_mb, vram_free_mb, cpu_cores, mem_total_mb, tags,
    max_concurrent, fenced, state, last_seen_pid_summary, foreign_occupied)
    SELECT id, host_id, device_key, host_ref, kind, model, runtime,
    vram_total_mb, vram_free_mb, cpu_cores, mem_total_mb, tags,
    max_concurrent, fenced, state, last_seen_pid_summary, foreign_occupied
    FROM device;

DROP TABLE device;
ALTER TABLE device_new RENAME TO device;

CREATE INDEX idx_device_host ON device(host_id);
CREATE INDEX idx_device_fenced ON device(fenced) WHERE fenced = 1;

UPDATE meta SET value = '004' WHERE key = 'schema_version';
