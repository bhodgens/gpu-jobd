package store_test

// foreign_policy_store_test.go covers migration 007 (brief P, new file
// only — committed gate files untouched apart from the sanctioned
// schema_version pins): foreign_policy (block|fit|ignore) + fit_margin_mb
// columns. Pins: the DB default is 'block'/2048, an upgrade from 006
// preserves rows/ids with the defaults, values round-trip through
// CreateJob -> GetJob/ListJobs/QueueFront, the legacy
// Requirements.AllowForeign=true maps to 'ignore' when no explicit policy
// is given, an explicit policy wins over the boolean, the CHECK rejects
// values outside the enum, and ListLeases/AllFences return terminal rows
// with state filtering.

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"

	"gpu-jobd/internal/store"
)

func newFPJob(key, policy string, margin int64) store.Job {
	return store.Job{
		IdempotencyKey: key,
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 1000},
		Command:        []string{"sleep", "1"},
		Submitter:      "fp-test",
		Priority:       "normal",
		State:          "queued",
		QueuedAt:       100,
		CreatedAt:      100,
		ForeignPolicy:  policy,
		FitMarginMB:    margin,
	}
}

func TestMigration007UpgradeKeepsRows(t *testing.T) {
	// Build a DB at 006 by hand (migrations 001-006), seed a job, then
	// store.Open applies 007 (a job-table REBUILD): rows and ids must
	// survive with the new columns at their defaults.
	dir := t.TempDir()
	path := dir + "/jobd.db"

	migs := store.Migrations()
	if len(migs) < 7 {
		t.Fatalf("Migrations() len = %d, want >= 7", len(migs))
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	for _, m := range migs[:6] {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("apply migration error = %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO job (idempotency_key, queue, command, submitter, state, queued_at, created_at)
		VALUES ('legacy-fp-1', 'gpu', '["true"]', 'old-client', 'queued', 10, 10)`); err != nil {
		t.Fatalf("seed job error = %v", err)
	}
	// Pre-007 the columns must not exist.
	if _, err := db.Exec(`SELECT foreign_policy FROM job`); err == nil {
		db.Close()
		t.Fatal("foreign_policy exists before migration 007")
	}
	db.Close()

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open (applies 007) error = %v", err)
	}
	defer st.Close()

	jobs, err := st.ListJobs("", "")
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ListJobs = (%v, %v), want the seeded row to survive the rebuild", jobs, err)
	}
	if jobs[0].IdempotencyKey != "legacy-fp-1" || jobs[0].ID != 1 {
		t.Fatalf("upgraded row = (id %d, key %q), want (id 1, legacy-fp-1) preserved",
			jobs[0].ID, jobs[0].IdempotencyKey)
	}
	if jobs[0].ForeignPolicy != "block" || jobs[0].FitMarginMB != 2048 {
		t.Fatalf("upgraded row defaults = (%q, %d), want (block, 2048)",
			jobs[0].ForeignPolicy, jobs[0].FitMarginMB)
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
		// Migration 008 (brief T) rides on top of the 007 rebuild; Open
		// lands the DB at the newest schema version.
		t.Fatalf("schema_version = %q, want %q", version, "009")
	}
	// The CHECK rejects policies outside the enum.
	if _, err := db2.Exec(`UPDATE job SET foreign_policy = 'bogus' WHERE id = 1`); err == nil {
		t.Fatal("foreign_policy CHECK accepted 'bogus', want rejection")
	}
	// The rebuild kept the FIFO index (007 recreates the 001 index set).
	var n int
	if err := db2.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name = 'idx_job_queue_state'`).Scan(&n); err != nil {
		t.Fatalf("index query error = %v", err)
	}
	if n != 1 {
		t.Fatalf("idx_job_queue_state after rebuild = %d, want 1", n)
	}
}

func TestForeignPolicyRoundTrip(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	// Unset -> normalized to the fit default (changed 2026-12-14; the DB
	// column default stays 'block' for pre-007 rebuilt rows) with the
	// 2048 margin.
	def, err := st.CreateJob(newFPJob("fp-default", "", 0))
	if err != nil {
		t.Fatalf("CreateJob(default) error = %v", err)
	}
	got, err := st.GetJob(def)
	if err != nil {
		t.Fatalf("GetJob error = %v", err)
	}
	if got.ForeignPolicy != "fit" || got.FitMarginMB != 2048 {
		t.Fatalf("default row = (%q, %d), want (fit, 2048)", got.ForeignPolicy, got.FitMarginMB)
	}

	// Explicit fit + margin round-trips through GetJob, ListJobs, QueueFront.
	fit, err := st.CreateJob(newFPJob("fp-fit", "fit", 4096))
	if err != nil {
		t.Fatalf("CreateJob(fit) error = %v", err)
	}
	got, err = st.GetJob(fit)
	if err != nil {
		t.Fatalf("GetJob(fit) error = %v", err)
	}
	if got.ForeignPolicy != "fit" || got.FitMarginMB != 4096 {
		t.Fatalf("fit row = (%q, %d), want (fit, 4096)", got.ForeignPolicy, got.FitMarginMB)
	}
	ignore, err := st.CreateJob(newFPJob("fp-ignore", "ignore", 1024))
	if err != nil {
		t.Fatalf("CreateJob(ignore) error = %v", err)
	}
	jobs, err := st.ListJobs("", "gpu")
	if err != nil || len(jobs) != 3 {
		t.Fatalf("ListJobs = (%d jobs, %v), want 3", len(jobs), err)
	}
	byID := map[int64]store.Job{}
	for _, j := range jobs {
		byID[j.ID] = j
	}
	if byID[fit].ForeignPolicy != "fit" || byID[ignore].ForeignPolicy != "ignore" {
		t.Fatalf("ListJobs round-trip = fit:%q ignore:%q", byID[fit].ForeignPolicy, byID[ignore].ForeignPolicy)
	}
	front, err := st.QueueFront("gpu")
	if err != nil || len(front) != 3 {
		t.Fatalf("QueueFront = (%d jobs, %v), want 3", len(front), err)
	}
	for _, j := range front {
		if j.ID == fit && (j.ForeignPolicy != "fit" || j.FitMarginMB != 4096) {
			t.Fatalf("QueueFront fit row = (%q, %d), want (fit, 4096)", j.ForeignPolicy, j.FitMarginMB)
		}
	}

	// TransitionJob with mutators must not clobber the columns.
	if err := st.TransitionJob(fit, "queued", "admitted", 200,
		func(j *store.Job) { j.RemotePID = nil }); err != nil {
		t.Fatalf("TransitionJob error = %v", err)
	}
	got, _ = st.GetJob(fit)
	if got.ForeignPolicy != "fit" || got.FitMarginMB != 4096 {
		t.Fatalf("policy lost across mutator transition = (%q, %d), want (fit, 4096)",
			got.ForeignPolicy, got.FitMarginMB)
	}
}

func TestForeignPolicyLegacyAllowForeignMapping(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	// allow_foreign=true with NO explicit policy -> 'ignore' (contract).
	j := newFPJob("legacy-on", "", 0)
	j.Req.AllowForeign = true
	id, err := st.CreateJob(j)
	if err != nil {
		t.Fatalf("CreateJob(legacy-on) error = %v", err)
	}
	got, _ := st.GetJob(id)
	if got.ForeignPolicy != "ignore" {
		t.Fatalf("allow_foreign legacy row policy = %q, want ignore", got.ForeignPolicy)
	}

	// allow_foreign=false, no policy -> fit (the default; block is now
	// opt-in-explicit).
	j = newFPJob("legacy-off", "", 0)
	id, err = st.CreateJob(j)
	if err != nil {
		t.Fatalf("CreateJob(legacy-off) error = %v", err)
	}
	got, _ = st.GetJob(id)
	if got.ForeignPolicy != "fit" {
		t.Fatalf("plain row policy = %q, want fit", got.ForeignPolicy)
	}

	// Explicit policy WINS over the boolean when both are provided.
	j = newFPJob("legacy-both", "fit", 0)
	j.Req.AllowForeign = true
	id, err = st.CreateJob(j)
	if err != nil {
		t.Fatalf("CreateJob(legacy-both) error = %v", err)
	}
	got, _ = st.GetJob(id)
	if got.ForeignPolicy != "fit" {
		t.Fatalf("explicit policy = %q, want fit (must win over allow_foreign)", got.ForeignPolicy)
	}

	// Invalid explicit policy -> error, nothing written.
	if _, err := st.CreateJob(newFPJob("legacy-bad", "bogus", 0)); err == nil {
		t.Fatal("CreateJob(foreign_policy=bogus) error = nil, want rejection")
	}
	if jobs, _ := st.ListJobs("", ""); len(jobs) != 3 {
		t.Fatalf("ListJobs after rejected insert = %d, want 3 (bad row must not exist)", len(jobs))
	}
}

// ---------------------------------------------------------------- list methods

func TestListLeasesAllStates(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	held, err := st.CreateLease(store.Lease{Holder: "h1", DeviceIDs: []string{"d1"}, Tags: []string{"interruptible"}, AcquiredAt: 10})
	if err != nil {
		t.Fatalf("CreateLease(held) error = %v", err)
	}
	rel, err := st.CreateLease(store.Lease{Holder: "h2", DeviceIDs: []string{"d2"}, AcquiredAt: 11})
	if err != nil {
		t.Fatalf("CreateLease(released) error = %v", err)
	}
	rev, err := st.CreateLease(store.Lease{Holder: "h3", DeviceIDs: []string{"d3"}, AcquiredAt: 12})
	if err != nil {
		t.Fatalf("CreateLease(revoked) error = %v", err)
	}
	if err := st.ReleaseLease(rel, "released", 20); err != nil {
		t.Fatalf("ReleaseLease error = %v", err)
	}
	if err := st.ReleaseLease(rev, "revoked", 21); err != nil {
		t.Fatalf("ReleaseLease(revoked) error = %v", err)
	}

	all, err := st.ListLeases("")
	if err != nil {
		t.Fatalf("ListLeases(\"\") error = %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("ListLeases all = %d rows, want 3 (terminal states included)", len(all))
	}
	byID := map[int64]store.Lease{}
	for _, l := range all {
		byID[l.ID] = l
	}
	if byID[held].State != "held" || byID[rel].State != "released" || byID[rev].State != "revoked" {
		t.Fatalf("states = (%q, %q, %q), want held/released/revoked",
			byID[held].State, byID[rel].State, byID[rev].State)
	}
	if byID[rel].ReleasedAt == nil || *byID[rel].ReleasedAt != 20 {
		t.Fatalf("released row ReleasedAt = %v, want 20", byID[rel].ReleasedAt)
	}

	heldOnly, err := st.ListLeases("held")
	if err != nil || len(heldOnly) != 1 || heldOnly[0].ID != held {
		t.Fatalf("ListLeases(held) = (%v, %v), want just the held lease", heldOnly, err)
	}
	none, err := st.ListLeases("expired")
	if err != nil || len(none) != 0 {
		t.Fatalf("ListLeases(expired) = (%v, %v), want empty", none, err)
	}
}

func TestAllFencesIncludesCleared(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	active, err := st.SetFence(store.Fence{DeviceIDs: []string{"d1"}, Reason: "maintenance", Actor: "ops", CreatedAt: ptr64(10)})
	if err != nil {
		t.Fatalf("SetFence(active) error = %v", err)
	}
	cleared, err := st.SetFence(store.Fence{DeviceIDs: []string{"d2"}, Reason: "old", Actor: "ops", CreatedAt: ptr64(9)})
	if err != nil {
		t.Fatalf("SetFence(cleared) error = %v", err)
	}
	if err := st.ClearFence(cleared, 30); err != nil {
		t.Fatalf("ClearFence error = %v", err)
	}

	all, err := st.AllFences("")
	if err != nil {
		t.Fatalf("AllFences(\"\") error = %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("AllFences all = %d rows, want 2 (cleared history included)", len(all))
	}
	byID := map[int64]store.Fence{}
	for _, f := range all {
		byID[f.ID] = f
	}
	if byID[active].State != "active" || byID[cleared].State != "cleared" {
		t.Fatalf("states = (%q, %q), want active/cleared", byID[active].State, byID[cleared].State)
	}
	if byID[cleared].ClearedAt == nil || *byID[cleared].ClearedAt != 30 {
		t.Fatalf("cleared row ClearedAt = %v, want 30", byID[cleared].ClearedAt)
	}

	activeOnly, err := st.AllFences("active")
	if err != nil || len(activeOnly) != 1 || activeOnly[0].ID != active {
		t.Fatalf("AllFences(active) = (%v, %v), want just the active fence", activeOnly, err)
	}
	// Consistency with the existing ActiveFences view.
	legacy, err := st.ActiveFences()
	if err != nil || len(legacy) != 1 || legacy[0].ID != active {
		t.Fatalf("ActiveFences = (%v, %v), want the same single active row", legacy, err)
	}
}

func ptr64(v int64) *int64 { return &v }
