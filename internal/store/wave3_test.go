package store_test

// Wave-3 brief C contract tests (new file only — committed gate assertions
// untouched): migration 003 event-CHECK rebuild, fence_cleared/ExpireFences,
// MarkDeviceForeign, UpsertDevice config preservation, UpdateDeviceConfig,
// CreateJob priority placement, Requirements.AllowForeign JSON round-trip,
// and ExpireLeases from a tick.

import (
	"database/sql"
	"encoding/json"
	"testing"

	_ "modernc.org/sqlite"

	"gpu-jobd/internal/store"
)

// ---------------------------------------------------------------- 003 migration

func TestMigration003RebuildsEventTable(t *testing.T) {
	// Build a database at version 002 by hand (001 + 002 SQL), insert a
	// row that the OLD CHECK rejects... it can't, so insert an allowed one,
	// then open through store.Open so 003 applies: rows must survive the
	// table rebuild and the version must bump.
	dir := t.TempDir()
	path := dir + "/jobd.db"

	migs := store.Migrations()
	if len(migs) < 3 {
		t.Fatalf("Migrations() len = %d, want >= 3", len(migs))
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	for _, m := range migs[:2] {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("apply 001/002 error = %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO event (ts, actor, type, entity_type, entity_id, detail)
		VALUES (10, 'sys', 'job_admitted', 'job', 7, '{}')`); err != nil {
		t.Fatalf("seed event error = %v", err)
	}
	// The old CHECK must reject job_canceled (proves we are at 001/002 shape).
	if _, err := db.Exec(`INSERT INTO event (ts, actor, type, entity_type, entity_id, detail)
		VALUES (11, 'sys', 'job_canceled', 'job', 7, '{}')`); err == nil {
		db.Close()
		t.Fatal("002-shape event table accepted job_canceled, want CHECK rejection")
	}
	db.Close()

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open (applies 003) error = %v", err)
	}
	defer st.Close()

	db2, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	defer db2.Close()
	var version string
	if err := db2.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil {
		t.Fatalf("read schema_version error = %v", err)
	}
	if version != "009" {
		t.Fatalf("schema_version = %q, want %q (migrations apply in order up to 008)", version, "009")
	}
	var n int
	if err := db2.QueryRow(`SELECT COUNT(*) FROM event WHERE type = 'job_admitted' AND entity_id = 7`).Scan(&n); err != nil {
		t.Fatalf("row-survival query error = %v", err)
	}
	if n != 1 {
		t.Fatalf("pre-migration event row count = %d, want 1 (rows must survive rebuild)", n)
	}
	// Indexes recreated by 003.
	if err := db2.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_event_entity','idx_event_type_ts')`).Scan(&n); err != nil {
		t.Fatalf("index query error = %v", err)
	}
	if n != 2 {
		t.Fatalf("event indexes after rebuild = %d, want 2", n)
	}
}

func TestAddEventEmittedTypes(t *testing.T) {
	st := newTestStore(t)
	// Every type the code emits must pass the rebuilt CHECK.
	types := []string{"job_canceled", "job_failed", "lease_renewed", "fence_cleared",
		"job_submitted", "job_admitted", "job_started", "job_ended", "job_reordered",
		"preempt_requested", "lease_revoked", "probe_result", "store_decision", "fence_set"}
	for i, typ := range types {
		if err := st.AddEvent(store.Event{
			Ts: int64(100 + i), Actor: "tester", Type: typ,
			EntityType: "job", EntityID: 1, Detail: map[string]any{"k": "v"},
		}); err != nil {
			t.Fatalf("AddEvent(%q) error = %v, want nil", typ, err)
		}
	}
	// Unknown types still rejected (CHECK not dropped).
	if err := st.AddEvent(store.Event{Ts: 999, Type: "not_a_real_type",
		EntityType: "job", EntityID: 1}); err == nil {
		t.Fatal("AddEvent(bogus type) error = nil, want CHECK rejection")
	}
	events, err := st.EventsFor("job", 1)
	if err != nil {
		t.Fatalf("EventsFor error = %v", err)
	}
	if len(events) != len(types) {
		t.Fatalf("EventsFor len = %d, want %d", len(events), len(types))
	}
}

// ---------------------------------------------------------------- fence audit + expiry

func TestClearFenceEmitsFenceCleared(t *testing.T) {
	st := newTestStore(t)
	id, err := st.SetFence(store.Fence{
		DeviceIDs: []string{"gpu-box-1:gpu0"},
		Reason:    "driver upgrade",
		Actor:     "alice",
		CreatedAt: int64Ptr(100),
	})
	if err != nil {
		t.Fatalf("SetFence error = %v", err)
	}
	if err := st.ClearFence(id, 300); err != nil {
		t.Fatalf("ClearFence error = %v", err)
	}
	events, err := st.EventsFor("fence", id)
	if err != nil {
		t.Fatalf("EventsFor(fence,%d) error = %v", id, err)
	}
	found := false
	for _, e := range events {
		if e.Type == "fence_cleared" && e.Ts == 300 {
			found = true
		}
	}
	if !found {
		t.Fatalf("no fence_cleared event after ClearFence (events: %+v)", events)
	}
}

func TestExpireFences(t *testing.T) {
	tests := []struct {
		name      string
		until     *int64
		now       int64
		wantFired bool
	}{
		{name: "past until expires", until: int64Ptr(200), now: 300, wantFired: true},
		{name: "until == now not expired", until: int64Ptr(300), now: 300, wantFired: false},
		{name: "future until untouched", until: int64Ptr(400), now: 300, wantFired: false},
		{name: "manual fence (until nil) never expires", until: nil, now: 1_000_000, wantFired: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newTestStore(t)
			id, err := st.SetFence(store.Fence{
				DeviceIDs: []string{"gpu-box-1:gpu0"},
				Reason:    "maintenance window",
				Actor:     "bob",
				CreatedAt: int64Ptr(100),
				Until:     tt.until,
			})
			if err != nil {
				t.Fatalf("SetFence error = %v", err)
			}

			ids, err := st.ExpireFences(tt.now)
			if err != nil {
				t.Fatalf("ExpireFences(%d) error = %v", tt.now, err)
			}
			fired := len(ids) == 1 && ids[0] == id
			if fired != tt.wantFired {
				t.Fatalf("ExpireFences fired = %v (ids %v), want %v", fired, ids, tt.wantFired)
			}

			active, err := st.ActiveFences()
			if err != nil {
				t.Fatalf("ActiveFences error = %v", err)
			}
			if tt.wantFired && len(active) != 0 {
				t.Fatalf("ActiveFences len = %d after expiry, want 0", len(active))
			}
			if !tt.wantFired && len(active) != 1 {
				t.Fatalf("ActiveFences len = %d, want 1 (fence must stay active)", len(active))
			}

			// An expired fence carries its fence_cleared audit event.
			if tt.wantFired {
				events, err := st.EventsFor("fence", id)
				if err != nil {
					t.Fatalf("EventsFor error = %v", err)
				}
				saw := false
				for _, e := range events {
					if e.Type == "fence_cleared" {
						saw = true
					}
				}
				if !saw {
					t.Fatalf("no fence_cleared event from ExpireFences (events: %+v)", events)
				}
			}
		})
	}

	// Idempotence: a second sweep reports nothing new.
	st := newTestStore(t)
	if _, err := st.SetFence(store.Fence{
		DeviceIDs: []string{"gpu-box-1:gpu0"}, Reason: "r", Actor: "a",
		CreatedAt: int64Ptr(100), Until: int64Ptr(200),
	}); err != nil {
		t.Fatalf("SetFence error = %v", err)
	}
	if ids, err := st.ExpireFences(300); err != nil || len(ids) != 1 {
		t.Fatalf("first ExpireFences = (%v, %v), want one id", ids, err)
	}
	if ids, err := st.ExpireFences(301); err != nil || len(ids) != 0 {
		t.Fatalf("second ExpireFences = (%v, %v), want none", ids, err)
	}
}

// ---------------------------------------------------------------- device occupancy / config

func TestMarkDeviceForeign(t *testing.T) {
	st := newTestStore(t)
	hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	if _, err := st.UpsertDevice(mkDevice(hostID, "gpu0")); err != nil {
		t.Fatalf("UpsertDevice error = %v", err)
	}

	if err := st.MarkDeviceForeign("gpu-box-1:gpu0", true, "pid 4123 test-kvq-fidelity 28100MB", 900); err != nil {
		t.Fatalf("MarkDeviceForeign error = %v", err)
	}
	devices, _ := st.ListDevices()
	if len(devices) != 1 {
		t.Fatalf("device count = %d, want 1", len(devices))
	}
	d := devices[0]
	if !d.ForeignOccupied {
		t.Fatal("ForeignOccupied = false after MarkDeviceForeign(true), want true")
	}
	if d.LastSeenPidSummary != "pid 4123 test-kvq-fidelity 28100MB" {
		t.Fatalf("LastSeenPidSummary = %q, want the pid summary", d.LastSeenPidSummary)
	}

	// Clear again (probe saw nothing this time).
	if err := st.MarkDeviceForeign("gpu-box-1:gpu0", false, "", 950); err != nil {
		t.Fatalf("MarkDeviceForeign(clear) error = %v", err)
	}
	devices, _ = st.ListDevices()
	if devices[0].ForeignOccupied {
		t.Fatal("ForeignOccupied = true after clear, want false")
	}

	// Unknown extID -> error.
	if err := st.MarkDeviceForeign("gpu-box-1:gpu9", true, "x", 1); err == nil {
		t.Fatal("MarkDeviceForeign(unknown) error = nil, want error")
	}
}

func TestUpsertDevicePreservesConfig(t *testing.T) {
	st := newTestStore(t)
	hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	d := mkDevice(hostID, "gpu0")
	d.MaxConcurrent = 4
	d.Tags = []string{"prod"}
	if _, err := st.UpsertDevice(d); err != nil {
		t.Fatalf("UpsertDevice seed error = %v", err)
	}
	if err := st.MarkDeviceForeign("gpu-box-1:gpu0", true, "pid 7 other 100MB", 500); err != nil {
		t.Fatalf("MarkDeviceForeign error = %v", err)
	}

	// A re-probe carrying no config/occupancy must NOT clobber stored values.
	reprobe := mkDevice(hostID, "gpu0")
	reprobe.MaxConcurrent = 0
	reprobe.Tags = nil
	reprobe.Model = "RTX 4090" // real probe data does update
	if _, err := st.UpsertDevice(reprobe); err != nil {
		t.Fatalf("UpsertDevice reprobe error = %v", err)
	}
	devices, _ := st.ListDevices()
	got := devices[0]
	if got.MaxConcurrent != 4 {
		t.Fatalf("MaxConcurrent = %d after reprobe, want 4 (preserved)", got.MaxConcurrent)
	}
	if len(got.Tags) != 1 || got.Tags[0] != "prod" {
		t.Fatalf("Tags = %v after reprobe, want [prod] (preserved)", got.Tags)
	}
	if !got.ForeignOccupied {
		t.Fatal("ForeignOccupied = false after occupancy-blind reprobe, want preserved true")
	}
	if got.LastSeenPidSummary != "pid 7 other 100MB" {
		t.Fatalf("LastSeenPidSummary = %q, want preserved summary", got.LastSeenPidSummary)
	}
	if got.Model != "RTX 4090" {
		t.Fatalf("Model = %q, want probed update", got.Model)
	}

	// An explicit MaxConcurrent still wins.
	d3 := mkDevice(hostID, "gpu0")
	d3.MaxConcurrent = 2
	if _, err := st.UpsertDevice(d3); err != nil {
		t.Fatalf("UpsertDevice explicit error = %v", err)
	}
	devices, _ = st.ListDevices()
	if devices[0].MaxConcurrent != 2 {
		t.Fatalf("MaxConcurrent = %d, want explicit 2", devices[0].MaxConcurrent)
	}
}

func TestUpdateDeviceConfig(t *testing.T) {
	st := newTestStore(t)
	hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}
	if _, err := st.UpsertDevice(mkDevice(hostID, "gpu0")); err != nil {
		t.Fatalf("UpsertDevice error = %v", err)
	}

	if err := st.UpdateDeviceConfig("gpu-box-1:gpu0", 3, []string{"shared", "lab"}); err != nil {
		t.Fatalf("UpdateDeviceConfig error = %v", err)
	}
	devices, _ := st.ListDevices()
	d := devices[0]
	if d.MaxConcurrent != 3 {
		t.Fatalf("MaxConcurrent = %d, want 3", d.MaxConcurrent)
	}
	if len(d.Tags) != 2 || d.Tags[0] != "shared" {
		t.Fatalf("Tags = %v, want [shared lab]", d.Tags)
	}

	// maxConcurrent <= 0 leaves it alone; nil tags leave tags alone.
	if err := st.UpdateDeviceConfig("gpu-box-1:gpu0", 0, nil); err != nil {
		t.Fatalf("UpdateDeviceConfig no-op error = %v", err)
	}
	devices, _ = st.ListDevices()
	if devices[0].MaxConcurrent != 3 || len(devices[0].Tags) != 2 {
		t.Fatalf("no-op UpdateDeviceConfig clobbered config: %+v", devices[0])
	}

	// Empty-but-non-nil tags clears them.
	if err := st.UpdateDeviceConfig("gpu-box-1:gpu0", 0, []string{}); err != nil {
		t.Fatalf("UpdateDeviceConfig clear-tags error = %v", err)
	}
	devices, _ = st.ListDevices()
	if len(devices[0].Tags) != 0 {
		t.Fatalf("Tags = %v, want cleared", devices[0].Tags)
	}

	// Unknown extID -> error.
	if err := st.UpdateDeviceConfig("gpu-box-1:gpu9", 1, nil); err == nil {
		t.Fatal("UpdateDeviceConfig(unknown) error = nil, want error")
	}
}

// ---------------------------------------------------------------- priority placement

func TestCreateJobPriorityPlacement(t *testing.T) {
	tests := []struct {
		name      string
		priority  string
		queuedAt  int64
		wantIndex int // expected position in QueueFront order
	}{
		{name: "high jumps ahead of normal", priority: "high", queuedAt: 1000, wantIndex: 0},
		{name: "low drops behind normal", priority: "low", queuedAt: 1000, wantIndex: 2},
		{name: "normal keeps its stamp", priority: "normal", queuedAt: 1000, wantIndex: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newTestStore(t)
			a, err := st.CreateJob(withPriority(mkJob("gpu", "p-a", 100), "normal"))
			if err != nil {
				t.Fatalf("CreateJob A error = %v", err)
			}
			b, err := st.CreateJob(withPriority(mkJob("gpu", "p-b", 200), "normal"))
			if err != nil {
				t.Fatalf("CreateJob B error = %v", err)
			}
			c, err := st.CreateJob(withPriority(mkJob("gpu", "p-c", 1000), tt.priority))
			if err != nil {
				t.Fatalf("CreateJob C error = %v", err)
			}
			_ = a
			_ = b

			front, err := st.QueueFront("gpu")
			if err != nil {
				t.Fatalf("QueueFront error = %v", err)
			}
			if len(front) != 3 {
				t.Fatalf("queue len = %d, want 3", len(front))
			}
			gotIdx := -1
			for i, j := range front {
				if j.ID == c {
					gotIdx = i
				}
			}
			if gotIdx != tt.wantIndex {
				t.Fatalf("job C at position %d, want %d (order: %v)", gotIdx, tt.wantIndex, jobIDs(front))
			}
			// Equal-priority FIFO among the normals stays intact.
			if front[0].ID == c && front[1].ID != a {
				t.Fatalf("normal jobs out of FIFO order behind high: %v", jobIDs(front))
			}
		})
	}
}

func TestCreateJobPriorityNoNormalQueued(t *testing.T) {
	// With no normal jobs ahead/behind, the caller's queued_at stands.
	st := newTestStore(t)
	c, err := st.CreateJob(withPriority(mkJob("gpu", "solo-high", 1000), "high"))
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	j, err := st.GetJob(c)
	if err != nil {
		t.Fatalf("GetJob error = %v", err)
	}
	if j.QueuedAt != 1000 {
		t.Fatalf("QueuedAt = %d, want 1000 (unchanged with no normal jobs)", j.QueuedAt)
	}
}

func withPriority(j store.Job, priority string) store.Job {
	j.Priority = priority
	return j
}

// ---------------------------------------------------------------- requirements JSON

func TestRequirementsAllowForeignRoundTrip(t *testing.T) {
	st := newTestStore(t)
	j := mkJob("gpu", "allow-foreign-1", 100)
	j.Req.AllowForeign = true
	id, err := st.CreateJob(j)
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	got, err := st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob error = %v", err)
	}
	if !got.Req.AllowForeign {
		t.Fatal("Req.AllowForeign = false after round-trip, want true")
	}
	// JSON round-trips through the store's requirements column and the
	// struct's own marshal/unmarshal pair.
	b, err := json.Marshal(got.Req)
	if err != nil {
		t.Fatalf("marshal error = %v", err)
	}
	var back store.Requirements
	if err := json.Unmarshal(b, &back); err != nil || !back.AllowForeign {
		t.Fatalf("JSON round-trip failed: %v %+v", err, back)
	}
}

// ---------------------------------------------------------------- lease sweep (finding 8)

func TestExpireLeasesFromTick(t *testing.T) {
	// The watchdog tick contract: ExpireLeases(now) flips TTL-breached held
	// leases out of ActiveLeases so the next admission sees freed devices.
	st := newTestStore(t)
	id, err := st.CreateLease(store.Lease{
		Holder:     "dead-agent",
		DeviceIDs:  []string{"gpu-box-1:gpu0"},
		AcquiredAt: 100,
		ExpiresAt:  int64Ptr(200),
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease error = %v", err)
	}
	if active, err := st.ActiveLeases(); err != nil || len(active) != 1 {
		t.Fatalf("ActiveLeases before sweep = (%v, %v), want 1", active, err)
	}
	ids, err := st.ExpireLeases(201)
	if err != nil {
		t.Fatalf("ExpireLeases error = %v", err)
	}
	if len(ids) != 1 || ids[0] != id {
		t.Fatalf("ExpireLeases ids = %v, want [%d]", ids, id)
	}
	if active, err := st.ActiveLeases(); err != nil || len(active) != 0 {
		t.Fatalf("ActiveLeases after sweep = (%v, %v), want empty", active, err)
	}
	// Re-sweep is a no-op (already expired).
	if ids, err := st.ExpireLeases(202); err != nil || len(ids) != 0 {
		t.Fatalf("second ExpireLeases = (%v, %v), want none", ids, err)
	}
}
