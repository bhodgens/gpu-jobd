-- gpu-jobd schema migration 009 (issue #9 follow-up): per-device occupancy
-- verdict TRI-STATE persistence.
--
-- device.occupancy_unknown: 1 when the newest probe could not answer the
-- occupancy question (GPU tool hung -> issue #9 timeout sentinel -> nil
-- ForeignPIDs), 0 when it answered (occupied OR authoritatively clean).
-- Before this column the stored pair (foreign_occupied, last_seen_pid_
-- summary) was two-state: "unknown" was indistinguishable from
-- "saw-nothing", so SetDeviceProbe skipped stamping entirely (issue #94
-- reading) and a host with a permanently-hung --showpids kept day-old VRAM
-- stamps while gates that need a known idle verdict silently abstained —
-- letting impossible specs (job 1026: 1024MB on a 512MB iGPU) into the
-- queue. With the column, stamps ALWAYS advance (SetDeviceProbe) and
-- freshness is truthful; occupancy_unknown is the axis admission gates
-- read to abstain.
--
-- All timestamps: Unix seconds UTC.

ALTER TABLE device ADD COLUMN occupancy_unknown INTEGER NOT NULL DEFAULT 0;

UPDATE meta SET value = '009' WHERE key = 'schema_version';
