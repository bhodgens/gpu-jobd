-- gpu-jobd schema migration 005
-- Notify back-channel (brief H): terminal-state jobs POST their outcome to
-- a client-supplied webhook instead of the client polling. notify_url is the
-- absolute http/https target ('' = no webhook); notify_state tracks delivery
-- (none = no URL, pending = delivery due, sent = 2xx received, failed =
-- give-up after the attempt budget). SQLite ALTER ADD COLUMN with a
-- non-NULL default is legal; the CHECK only constrains the new column.
-- All timestamps: Unix seconds UTC.

ALTER TABLE job ADD COLUMN notify_url TEXT NOT NULL DEFAULT '';
ALTER TABLE job ADD COLUMN notify_state TEXT NOT NULL DEFAULT 'none'
    CHECK (notify_state IN ('none','pending','sent','failed'));

-- The notify worker's scan: pending deliveries only.
CREATE INDEX idx_job_notify_pending ON job(notify_state)
    WHERE notify_state = 'pending';

UPDATE meta SET value = '005' WHERE key = 'schema_version';
