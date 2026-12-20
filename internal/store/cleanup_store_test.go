package store_test

// cleanup_store_test.go covers migration 006 (brief K): cleanup_orphans
// promoted from the may_preempt_tags "cleanup-orphans" convention to a
// first-class job column. Pins: the upgrade keeps pre-existing rows with
// the column default 0, a true value round-trips through CreateJob ->
// GetJob / ListJobs / QueueFront, and the mutator path of TransitionJob
// persists it.

import (
	"database/sql"
	"testing"

	"gpu-jobd/internal/store"
)

func newCleanupJob(key string) store.Job {
	return store.Job{
		IdempotencyKey: key,
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 1000},
		Command:        []string{"sleep", "1"},
		Submitter:      "cleanup-test",
		Priority:       "normal",
		State:          "queued",
		QueuedAt:       100,
		CreatedAt:      100,
	}
}

func TestMigration006UpgradeKeepsRows(t *testing.T) {
	// Build a DB at 005 by hand (migrations 001-005), seed a job, then
	// store.Open applies 006: the row must survive with cleanup_orphans
	// defaulting to 0 and the version must bump to 006.
	dir := t.TempDir()
	path := dir + "/jobd.db"

	migs := store.Migrations()
	if len(migs) < 6 {
		t.Fatalf("Migrations() len = %d, want >= 6", len(migs))
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	for _, m := range migs[:5] {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("apply migration error = %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO job (idempotency_key, queue, command, submitter, state, queued_at, created_at)
		VALUES ('legacy-cleanup-1', 'gpu', '["true"]', 'old-client', 'queued', 10, 10)`); err != nil {
		t.Fatalf("seed job error = %v", err)
	}
	// Pre-006 the column must not exist.
	if _, err := db.Exec(`SELECT cleanup_orphans FROM job`); err == nil {
		db.Close()
		t.Fatal("cleanup_orphans exists before migration 006")
	}
	db.Close()

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open (applies 006) error = %v", err)
	}
	defer st.Close()

	jobs, err := st.ListJobs("", "")
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ListJobs = (%v, %v), want the seeded row to survive", jobs, err)
	}
	if jobs[0].CleanupOrphans {
		t.Fatalf("upgraded row CleanupOrphans = true, want default false")
	}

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
		t.Fatalf("schema_version = %q, want %q", version, "009")
	}
	// The column is NOT NULL DEFAULT 0 at the SQL level.
	var col int
	if err := db2.QueryRow(`SELECT cleanup_orphans FROM job WHERE idempotency_key = 'legacy-cleanup-1'`).Scan(&col); err != nil {
		t.Fatalf("read cleanup_orphans error = %v", err)
	}
	if col != 0 {
		t.Fatalf("cleanup_orphans raw value = %d, want 0", col)
	}
}

func TestCleanupOrphansRoundTrip(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	// false -> stays false (default).
	off := newCleanupJob("cleanup-off")
	offID, err := st.CreateJob(off)
	if err != nil {
		t.Fatalf("CreateJob(off) error = %v", err)
	}
	got, err := st.GetJob(offID)
	if err != nil {
		t.Fatalf("GetJob(off) error = %v", err)
	}
	if got.CleanupOrphans {
		t.Fatalf("GetJob(off).CleanupOrphans = true, want false")
	}

	// true -> round-trips through GetJob, ListJobs, QueueFront.
	on := newCleanupJob("cleanup-on")
	on.CleanupOrphans = true
	onID, err := st.CreateJob(on)
	if err != nil {
		t.Fatalf("CreateJob(on) error = %v", err)
	}
	got, err = st.GetJob(onID)
	if err != nil {
		t.Fatalf("GetJob(on) error = %v", err)
	}
	if !got.CleanupOrphans {
		t.Fatalf("GetJob(on).CleanupOrphans = false, want true")
	}
	jobs, err := st.ListJobs("", "gpu")
	if err != nil || len(jobs) != 2 {
		t.Fatalf("ListJobs = (%d jobs, %v), want 2", len(jobs), err)
	}
	byID := map[int64]store.Job{}
	for _, j := range jobs {
		byID[j.ID] = j
	}
	if !byID[onID].CleanupOrphans || byID[offID].CleanupOrphans {
		t.Fatalf("ListJobs round-trip = on:%v off:%v, want true/false",
			byID[onID].CleanupOrphans, byID[offID].CleanupOrphans)
	}
	front, err := st.QueueFront("gpu")
	if err != nil || len(front) != 2 {
		t.Fatalf("QueueFront = (%d jobs, %v), want 2", len(front), err)
	}
	found := false
	for _, j := range front {
		if j.ID == onID && j.CleanupOrphans {
			found = true
		}
		if j.ID == offID && j.CleanupOrphans {
			t.Fatal("QueueFront: default row reports CleanupOrphans = true, want false")
		}
	}
	if !found {
		t.Fatal("QueueFront: CleanupOrphans = false for opted-in row, want true")
	}

	// TransitionJob with no mutators must not clobber the column.
	if err := st.TransitionJob(onID, "queued", "admitted", 200); err != nil {
		t.Fatalf("TransitionJob error = %v", err)
	}
	got, _ = st.GetJob(onID)
	if !got.CleanupOrphans {
		t.Fatal("CleanupOrphans lost across a no-mutator transition")
	}

	// TransitionJob mutator path persists an explicit value (true stays true).
	if err := st.TransitionJob(onID, "admitted", "running", 201,
		func(j *store.Job) { j.RemotePID = nil }); err != nil {
		t.Fatalf("TransitionJob(mutator) error = %v", err)
	}
	got, _ = st.GetJob(onID)
	if !got.CleanupOrphans {
		t.Fatal("CleanupOrphans lost across a mutator transition, want true preserved")
	}
}
