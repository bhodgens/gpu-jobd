-- gpu-jobd schema migration 003
-- Event audit-completeness fix: the 001 CHECK list omitted types the code
-- actually emits (job_canceled, job_failed, lease_renewed) plus fence_cleared
-- auto-emit; AddEvent errors were swallowed, so those audit rows were
-- silently lost. SQLite cannot ALTER a CHECK constraint: rebuild the table.
-- Device also gains foreign_occupied: probe-reported foreign-process
-- occupancy that feeds scheduler admission.
-- All timestamps: Unix seconds UTC.

-- ---------------------------------------------------------------- event rebuild
CREATE TABLE event_new (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    ts         INTEGER NOT NULL,
    actor      TEXT    NOT NULL DEFAULT 'system',
    type       TEXT    NOT NULL CHECK (type IN
               ('job_submitted','job_admitted','job_started','job_ended',
                'job_canceled','job_failed','job_reordered',
                'preempt_requested','lease_revoked','lease_renewed',
                'probe_result','store_decision','fence_set','fence_cleared')),
    entity_type TEXT   NOT NULL,                    -- 'job','device','host','lease','fence'
    entity_id  INTEGER,
    detail     TEXT    NOT NULL DEFAULT '{}'        -- JSON payload
);

INSERT INTO event_new (id, ts, actor, type, entity_type, entity_id, detail)
    SELECT id, ts, actor, type, entity_type, entity_id, detail FROM event;

DROP TABLE event;
ALTER TABLE event_new RENAME TO event;

CREATE INDEX idx_event_entity ON event(entity_type, entity_id, id);
CREATE INDEX idx_event_type_ts ON event(type, ts);

-- ---------------------------------------------------------------- device occupancy
ALTER TABLE device ADD COLUMN foreign_occupied INTEGER NOT NULL DEFAULT 0;

UPDATE meta SET value = '003' WHERE key = 'schema_version';
