-- gpu-jobd schema migration 006
-- Orphan cleanup promoted from the may_preempt_tags "cleanup-orphans"
-- convention (brief I stopgap) to a first-class job option (brief K):
-- cleanup_orphans = 1 asks the broker to TERM (then KILL after the grace
-- window) the job's process group once the wrapper exits. Legacy jobs that
-- still carry the magic tag keep working: the scheduler ORs the column with
-- the tag check. SQLite ALTER ADD COLUMN with a non-NULL default is legal;
-- existing rows get 0 (no cleanup), matching the pre-convention behavior.

ALTER TABLE job ADD COLUMN cleanup_orphans INTEGER NOT NULL DEFAULT 0;

UPDATE meta SET value = '006' WHERE key = 'schema_version';
