// Package store_test is the contract test gate for internal/store (C1).
//
// These tests define the acceptance criteria for the whole store branch:
// they must pass unmodified once 01-schema-and-migrate + 02-store land.
package store_test

import (
	"database/sql"
	"fmt"
	"testing"

	_ "modernc.org/sqlite"

	"gpu-jobd/internal/store"
)

// ---------------------------------------------------------------- helpers

// newTestStore opens a fresh in-memory store and registers cleanup.
func newTestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:) error = %v, want nil", err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("Close() error = %v, want nil", cerr)
		}
	})
	return st
}

// mkHost returns a minimal valid Host.
func mkHost(name string) store.Host {
	return store.Host{
		Name:           name,
		SSHTarget:      "user@" + name,
		SSHPort:        22,
		Tags:           []string{"lab"},
		ProbeIntervalS: 60,
		State:          "up",
	}
}

// mkJob returns a minimal valid Job for the given queue and FIFO timestamp.
func mkJob(queue, key string, queuedAt int64) store.Job {
	return store.Job{
		IdempotencyKey: key,
		Queue:          queue,
		Req: store.Requirements{
			GPUs:       1,
			VRAMEachMB: 4096,
		},
		Command:        []string{"echo", "hi"},
		Submitter:      "tester",
		Priority:       "normal",
		Signature:      "sig-" + key,
		MayPreemptTags: []string{},
		DeviceIDs:      []string{},
		LogPath:        "/tmp/job.log",
		QueuedAt:       queuedAt,
		CreatedAt:      queuedAt,
	}
}

// mkDevice returns a minimal valid gpu Device on the given host id.
func mkDevice(hostID int64, key string) store.Device {
	return store.Device{
		HostID:        hostID,
		DeviceKey:     key,
		Kind:          "gpu",
		Model:         "V100",
		Runtime:       "cuda",
		Tags:          []string{},
		MaxConcurrent: 1,
		State:         "unknown",
	}
}

func int64Ptr(v int64) *int64 { return &v }

// jobsEqualID reports the ID sequence of a job slice as a comparable string.
func jobIDs(jobs []store.Job) []int64 {
	ids := make([]int64, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	return ids
}

func equalIDs(t *testing.T, got, want []int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("len(ids) = %d, want %d (got %v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids[%d] = %d, want %d (full: got %v, want %v)", i, got[i], want[i], got, want)
		}
	}
}

// ---------------------------------------------------------------- T1: F1
// migrations + Open(":memory:")

func TestOpenAppliesMigrations(t *testing.T) {
	st := newTestStore(t)

	// All 8 tables exist and behave: read paths return empty, non-error.
	hosts, err := st.ListHosts()
	if err != nil {
		t.Fatalf("ListHosts() error = %v, want nil", err)
	}
	if len(hosts) != 0 {
		t.Fatalf("ListHosts() len = %d, want 0", len(hosts))
	}

	devices, err := st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices() error = %v, want nil", err)
	}
	if len(devices) != 0 {
		t.Fatalf("ListDevices() len = %d, want 0", len(devices))
	}

	fences, err := st.ActiveFences()
	if err != nil {
		t.Fatalf("ActiveFences() error = %v, want nil", err)
	}
	if len(fences) != 0 {
		t.Fatalf("ActiveFences() len = %d, want 0", len(fences))
	}

	leases, err := st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases() error = %v, want nil", err)
	}
	if len(leases) != 0 {
		t.Fatalf("ActiveLeases() len = %d, want 0", len(leases))
	}

	jobs, err := st.ListJobs("", "")
	if err != nil {
		t.Fatalf("ListJobs(\"\",\"\") error = %v, want nil", err)
	}
	if len(jobs) != 0 {
		t.Fatalf("ListJobs(\"\",\"\") len = %d, want 0", len(jobs))
	}
}

func TestSchemaVersion(t *testing.T) {
	// Open against a file-backed DB so we can inspect meta directly after Close.
	dir := t.TempDir()
	path := dir + "/jobd.db"

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q) error = %v, want nil", path, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v, want nil", err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v, want nil", err)
	}
	defer db.Close()

	var version string
	err = db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version)
	if err != nil {
		t.Fatalf("query meta schema_version error = %v, want nil", err)
	}
	if version != "009" {
		t.Fatalf("schema_version = %q, want %q", version, "009")
	}

	// The embedded migration list must exist and be ordered.
	migs := store.Migrations()
	if len(migs) < 5 {
		t.Fatalf("Migrations() len = %d, want >= 5 (001_init + 002_watchdog + 003_events + 004_probe_age + 005_notify)", len(migs))
	}
}

// ---------------------------------------------------------------- T2: F2
// job CRUD + idempotency + FIFO + CAS + reorder

func TestCreateJobIdempotent(t *testing.T) {
	st := newTestStore(t)

	id1, err := st.CreateJob(mkJob("gpu", "idem-1", 100))
	if err != nil {
		t.Fatalf("CreateJob #1 error = %v, want nil", err)
	}

	id2, err := st.CreateJob(mkJob("gpu", "idem-1", 100))
	if err != nil {
		t.Fatalf("CreateJob #2 (same idempotency_key) error = %v, want nil", err)
	}

	if id1 != id2 {
		t.Fatalf("idempotent CreateJob: id1 = %d, id2 = %d, want equal", id1, id2)
	}

	jobs, err := st.ListJobs("", "")
	if err != nil {
		t.Fatalf("ListJobs(\"\",\"\") error = %v, want nil", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("job count after duplicate submit = %d, want 1", len(jobs))
	}
}

func TestQueueFrontFIFO(t *testing.T) {
	tests := []struct {
		name      string
		queuedAt  []int64 // per job, in insertion order
		wantOrder []int64 // expected index into insertion order
	}{
		{
			name:      "orders by queued_at",
			queuedAt:  []int64{300, 100, 200},
			wantOrder: []int64{1, 2, 0},
		},
		{
			name:      "ties break by id",
			queuedAt:  []int64{100, 100, 100},
			wantOrder: []int64{0, 1, 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newTestStore(t)

			ids := make([]int64, len(tt.queuedAt))
			for i, qa := range tt.queuedAt {
				id, err := st.CreateJob(mkJob("gpu", fmt.Sprintf("j%d", i), qa))
				if err != nil {
					t.Fatalf("CreateJob %d error = %v, want nil", i, err)
				}
				ids[i] = id
			}

			front, err := st.QueueFront("gpu")
			if err != nil {
				t.Fatalf("QueueFront(gpu) error = %v, want nil", err)
			}

			want := make([]int64, len(tt.wantOrder))
			for i, idx := range tt.wantOrder {
				want[i] = ids[idx]
			}
			equalIDs(t, jobIDs(front), want)
		})
	}
}

func TestTransitionJobCAS(t *testing.T) {
	tests := []struct {
		name    string
		from    string
		to      string
		wantErr bool
	}{
		{name: "valid queued->running", from: "queued", to: "running", wantErr: false},
		{name: "wrong from-state", from: "running", to: "done", wantErr: true},
		{name: "invalid from-state", from: "nonexistent", to: "done", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newTestStore(t)
			id, err := st.CreateJob(mkJob("gpu", "cas-"+tt.name, 100))
			if err != nil {
				t.Fatalf("CreateJob error = %v, want nil", err)
			}

			err = st.TransitionJob(id, tt.from, tt.to, 200, func(j *store.Job) {
				j.LogPath = "/tmp/mutated.log"
			})

			if tt.wantErr && err == nil {
				t.Fatal("TransitionJob with wrong from-state error = nil, want error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("TransitionJob error = %v, want nil", err)
			}

			// State must be unchanged after a rejected transition.
			if tt.wantErr {
				j, gerr := st.GetJob(id)
				if gerr != nil {
					t.Fatalf("GetJob error = %v, want nil", gerr)
				}
				if j.State != "queued" {
					t.Fatalf("state after rejected transition = %q, want %q", j.State, "queued")
				}
				if j.LogPath == "/tmp/mutated.log" {
					t.Fatal("mutator applied on rejected transition, want no side effects")
				}
			}
		})
	}

	// A successful transition persists the new state and mutator effects.
	t.Run("valid transition persists state and mutator", func(t *testing.T) {
		st := newTestStore(t)
		id, err := st.CreateJob(mkJob("gpu", "cas-ok", 100))
		if err != nil {
			t.Fatalf("CreateJob error = %v, want nil", err)
		}

		if err := st.TransitionJob(id, "queued", "running", 200, func(j *store.Job) {
			j.LogPath = "/tmp/ran.log"
		}); err != nil {
			t.Fatalf("TransitionJob error = %v, want nil", err)
		}

		j, err := st.GetJob(id)
		if err != nil {
			t.Fatalf("GetJob error = %v, want nil", err)
		}
		if j.State != "running" {
			t.Fatalf("state = %q, want %q", j.State, "running")
		}
		if j.LogPath != "/tmp/ran.log" {
			t.Fatalf("LogPath = %q, want %q", j.LogPath, "/tmp/ran.log")
		}
	})
}

func TestReorder(t *testing.T) {
	st := newTestStore(t)

	// Insert A, B, C with increasing FIFO timestamps.
	ids := make([]int64, 3)
	names := []string{"A", "B", "C"}
	for i, n := range names {
		id, err := st.CreateJob(mkJob("gpu", "reorder-"+n, int64(100+i)))
		if err != nil {
			t.Fatalf("CreateJob %s error = %v, want nil", n, err)
		}
		ids[i] = id
	}
	jobB := ids[1]

	if err := st.Reorder(jobB, 1, "alice", 500); err != nil {
		t.Fatalf("Reorder(jobB, 1) error = %v, want nil", err)
	}

	// jobB now first: B, A, C.
	front, err := st.QueueFront("gpu")
	if err != nil {
		t.Fatalf("QueueFront(gpu) error = %v, want nil", err)
	}
	want := []int64{jobB, ids[0], ids[2]}
	equalIDs(t, jobIDs(front), want)

	// A job_reordered event was recorded for jobB.
	events, err := st.EventsFor("job", jobB)
	if err != nil {
		t.Fatalf("EventsFor(job, jobB) error = %v, want nil", err)
	}
	found := false
	for _, e := range events {
		if e.Type == "job_reordered" {
			found = true
		}
	}
	if !found {
		t.Fatal("no job_reordered event recorded for reordered job")
	}
}

// ---------------------------------------------------------------- T3: F3
// hosts/devices upsert + probe update

func TestUpsertDeviceExtID(t *testing.T) {
	st := newTestStore(t)

	hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
	if err != nil {
		t.Fatalf("UpsertHost error = %v, want nil", err)
	}

	// First insert, then upsert with the same (host, device_key).
	id1, err := st.UpsertDevice(mkDevice(hostID, "gpu0"))
	if err != nil {
		t.Fatalf("UpsertDevice #1 error = %v, want nil", err)
	}

	d2 := mkDevice(hostID, "gpu0")
	d2.Model = "RTX 4090"
	d2.Runtime = "cuda"
	d2.VRAMTotalMB = int64Ptr(24564)
	id2, err := st.UpsertDevice(d2)
	if err != nil {
		t.Fatalf("UpsertDevice #2 error = %v, want nil", err)
	}

	if id1 != id2 {
		t.Fatalf("upsert with same (host, device_key): id1 = %d, id2 = %d, want equal", id1, id2)
	}

	devices, err := st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices() error = %v, want nil", err)
	}
	if len(devices) != 1 {
		t.Fatalf("device count after upsert = %d, want 1", len(devices))
	}

	d := devices[0]
	if d.ExtID != "gpu-box-1:gpu0" {
		t.Fatalf("ExtID = %q, want %q", d.ExtID, "gpu-box-1:gpu0")
	}
	if d.Model != "RTX 4090" {
		t.Fatalf("Model = %q, want updated %q", d.Model, "RTX 4090")
	}
	if d.VRAMTotalMB == nil || *d.VRAMTotalMB != 24564 {
		t.Fatalf("VRAMTotalMB = %v, want 24564", d.VRAMTotalMB)
	}
}

func TestSetDeviceProbe(t *testing.T) {
	tests := []struct {
		name       string
		vramFreeMB *int64
		pidSummary string
	}{
		{name: "with values", vramFreeMB: int64Ptr(1234), pidSummary: "pid 4242 python"},
		{name: "nil vram free", vramFreeMB: nil, pidSummary: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newTestStore(t)

			hostID, err := st.UpsertHost(mkHost("gpu-box-1"))
			if err != nil {
				t.Fatalf("UpsertHost error = %v, want nil", err)
			}
			if _, err := st.UpsertDevice(mkDevice(hostID, "gpu0")); err != nil {
				t.Fatalf("UpsertDevice error = %v, want nil", err)
			}

			if err := st.SetDeviceProbe("gpu-box-1:gpu0", tt.vramFreeMB, tt.pidSummary, 900); err != nil {
				t.Fatalf("SetDeviceProbe error = %v, want nil", err)
			}

			devices, err := st.ListDevices()
			if err != nil {
				t.Fatalf("ListDevices() error = %v, want nil", err)
			}
			if len(devices) != 1 {
				t.Fatalf("device count = %d, want 1", len(devices))
			}
			d := devices[0]

			if tt.vramFreeMB == nil {
				if d.VRAMFreeMB != nil {
					t.Fatalf("VRAMFreeMB = %v, want nil", *d.VRAMFreeMB)
				}
			} else {
				if d.VRAMFreeMB == nil || *d.VRAMFreeMB != *tt.vramFreeMB {
					t.Fatalf("VRAMFreeMB = %v, want %d", d.VRAMFreeMB, *tt.vramFreeMB)
				}
			}
			// pidSummary is unused by SetDeviceProbe since the issue #9
			// stamp change: the summary/verdict belongs to
			// MarkDeviceForeign (unknown != saw-nothing). The stored
			// summary is preserved untouched here.
			if d.LastSeenPidSummary != "" {
				t.Fatalf("LastSeenPidSummary = %q, want \"\" (SetDeviceProbe no longer writes summaries)", d.LastSeenPidSummary)
			}
		})
	}
}

// ---------------------------------------------------------------- T4: F4
// leases / fences / events / duration median

func TestLeaseLifecycle(t *testing.T) {
	st := newTestStore(t)

	l := store.Lease{
		Holder:     "agent-7",
		DeviceIDs:  []string{"gpu-box-1:gpu0"},
		Tags:       []string{"interruptible"},
		AcquiredAt: 100,
		State:      "held",
	}
	id, err := st.CreateLease(l)
	if err != nil {
		t.Fatalf("CreateLease error = %v, want nil", err)
	}

	active, err := st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases error = %v, want nil", err)
	}
	if len(active) != 1 {
		t.Fatalf("ActiveLeases len = %d, want 1", len(active))
	}

	if err := st.ReleaseLease(id, "revoked", 200); err != nil {
		t.Fatalf("ReleaseLease(id, revoked) error = %v, want nil", err)
	}

	active, err = st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases after release error = %v, want nil", err)
	}
	if len(active) != 0 {
		t.Fatalf("ActiveLeases len after revoke = %d, want 0", len(active))
	}
}

func TestFenceActive(t *testing.T) {
	tests := []struct {
		name  string
		until *int64
	}{
		{name: "manual fence (until=nil)", until: nil},
		{name: "timed fence", until: int64Ptr(9999)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newTestStore(t)

			f := store.Fence{
				DeviceIDs: []string{"gpu-box-1:gpu0", "gpu-box-1:gpu1"},
				Reason:    "driver upgrade",
				Actor:     "alice",
				CreatedAt: int64Ptr(100),
				Until:     tt.until,
				State:     "active",
			}
			id, err := st.SetFence(f)
			if err != nil {
				t.Fatalf("SetFence error = %v, want nil", err)
			}

			active, err := st.ActiveFences()
			if err != nil {
				t.Fatalf("ActiveFences error = %v, want nil", err)
			}
			if len(active) != 1 {
				t.Fatalf("ActiveFences len = %d, want 1", len(active))
			}
			if active[0].Reason != "driver upgrade" {
				t.Fatalf("fence Reason = %q, want %q", active[0].Reason, "driver upgrade")
			}

			if err := st.ClearFence(id, 300); err != nil {
				t.Fatalf("ClearFence error = %v, want nil", err)
			}

			active, err = st.ActiveFences()
			if err != nil {
				t.Fatalf("ActiveFences after clear error = %v, want nil", err)
			}
			if len(active) != 0 {
				t.Fatalf("ActiveFences len after clear = %d, want 0", len(active))
			}
		})
	}
}

func TestDurationMedian(t *testing.T) {
	st := newTestStore(t)
	jobID, err := st.CreateJob(mkJob("gpu", "dur-job", 100))
	if err != nil {
		t.Fatalf("CreateJob error = %v, want nil", err)
	}

	tests := []struct {
		name    string
		sig     string
		samples []int64
		want    *float64
	}{
		{
			name:    "odd count",
			sig:     "sig-odd",
			samples: []int64{100, 200, 300},
			want:    floatPtr(200.0),
		},
		{
			name:    "even count averages middle pair",
			sig:     "sig-even",
			samples: []int64{100, 200},
			want:    floatPtr(150.0),
		},
		{
			name:    "unknown signature",
			sig:     "sig-never-seen",
			samples: nil,
			want:    nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i, s := range tt.samples {
				if err := st.AddDurationSample(tt.sig, s, jobID, int64(1000+i)); err != nil {
					t.Fatalf("AddDurationSample(%d) error = %v, want nil", s, err)
				}
			}

			got, err := st.DurationMedian(tt.sig)
			if err != nil {
				t.Fatalf("DurationMedian(%q) error = %v, want nil", tt.sig, err)
			}
			if tt.want == nil {
				if got != nil {
					t.Fatalf("DurationMedian(%q) = %v, want nil", tt.sig, *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("DurationMedian(%q) = nil, want %v", tt.sig, *tt.want)
			}
			if *got != *tt.want {
				t.Fatalf("DurationMedian(%q) = %v, want %v", tt.sig, *got, *tt.want)
			}
		})
	}
}

func floatPtr(f float64) *float64 { return &f }
