package store_test

// notify_store_test.go (brief H, problem 2, store half): migration 005
// notify columns — CreateJob persistence defaults, GetJob round-trip,
// SetNotifyState transitions/validation, and the 004->005 upgrade keeping
// existing rows at the column defaults.

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"

	"gpu-jobd/internal/store"
)

func TestCreateJobNotifyDefaults(t *testing.T) {
	st := newTestStore(t)

	tests := []struct {
		name          string
		notifyURL     string
		wantURL       string
		wantInitState string
	}{
		{"no webhook", "", "", "none"},
		{"with webhook", "https://hooks.example.com/done", "https://hooks.example.com/done", "pending"},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			j := mkJob("gpu", "notify-def-"+tc.name, int64(100+i))
			j.NotifyURL = tc.notifyURL
			id, err := st.CreateJob(j)
			if err != nil {
				t.Fatalf("CreateJob error = %v", err)
			}
			got, err := st.GetJob(id)
			if err != nil {
				t.Fatalf("GetJob error = %v", err)
			}
			if got.NotifyURL != tc.wantURL {
				t.Fatalf("NotifyURL = %q, want %q", got.NotifyURL, tc.wantURL)
			}
			if got.NotifyState != tc.wantInitState {
				t.Fatalf("NotifyState = %q, want %q", got.NotifyState, tc.wantInitState)
			}
		})
	}
}

func TestSetNotifyStateTransitions(t *testing.T) {
	st := newTestStore(t)
	j := mkJob("gpu", "notify-state-1", 100)
	j.NotifyURL = "http://127.0.0.1:9/wh"
	id, err := st.CreateJob(j)
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}

	// Legal transitions in the delivery order.
	for _, state := range []string{"sent", "pending", "failed", "none"} {
		if err := st.SetNotifyState(id, state); err != nil {
			t.Fatalf("SetNotifyState(%q) error = %v, want nil", state, err)
		}
		got, err := st.GetJob(id)
		if err != nil {
			t.Fatalf("GetJob error = %v", err)
		}
		if got.NotifyState != state {
			t.Fatalf("NotifyState = %q, want %q", got.NotifyState, state)
		}
		if got.NotifyURL != j.NotifyURL {
			t.Fatalf("NotifyURL = %q after SetNotifyState, want %q (untouched)", got.NotifyURL, j.NotifyURL)
		}
	}

	// Invalid state rejected before any write.
	if err := st.SetNotifyState(id, "zzz"); err == nil {
		t.Fatal("SetNotifyState(zzz) error = nil, want invalid-state error")
	}
	got, _ := st.GetJob(id)
	if got.NotifyState != "none" {
		t.Fatalf("NotifyState = %q after rejected write, want unchanged %q", got.NotifyState, "none")
	}

	// Unknown job carries "not found" (the api 404 mapper keys on it).
	if err := st.SetNotifyState(424242, "sent"); err == nil {
		t.Fatal("SetNotifyState(unknown) error = nil, want not-found error")
	} else if !contains(err.Error(), "not found") {
		t.Fatalf("SetNotifyState(unknown) error = %v, want it to carry \"not found\"", err)
	}
}

func TestMigration005UpgradeKeepsRows(t *testing.T) {
	// Build a DB at 004 by hand (migrations 001-004), seed a job, then
	// store.Open applies 005: the row must survive with the column
	// defaults ('', 'none') and the version must bump to 005.
	dir := t.TempDir()
	path := dir + "/jobd.db"

	migs := store.Migrations()
	if len(migs) < 5 {
		t.Fatalf("Migrations() len = %d, want >= 5", len(migs))
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	for _, m := range migs[:4] {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("apply migration error = %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO job (idempotency_key, queue, command, submitter, state, queued_at, created_at)
		VALUES ('legacy-1', 'gpu', '["true"]', 'old-client', 'queued', 10, 10)`); err != nil {
		t.Fatalf("seed job error = %v", err)
	}
	// Pre-005 the notify columns must not exist.
	if _, err := db.Exec(`SELECT notify_url FROM job`); err == nil {
		db.Close()
		t.Fatal("notify_url exists before migration 005")
	}
	db.Close()

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open (applies 005) error = %v", err)
	}
	defer st.Close()

	jobs, err := st.ListJobs("", "")
	if err != nil || len(jobs) != 1 {
		t.Fatalf("ListJobs = (%v, %v), want the seeded row to survive", jobs, err)
	}
	j := jobs[0]
	if j.NotifyURL != "" || j.NotifyState != "none" {
		t.Fatalf("pre-existing row defaults = (%q, %q), want (\"\", \"none\")", j.NotifyURL, j.NotifyState)
	}
	if err := st.SetNotifyState(j.ID, "pending"); err != nil {
		t.Fatalf("SetNotifyState on upgraded row error = %v", err)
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
	if version != "006" {
		t.Fatalf("schema_version = %q, want %q", version, "006")
	}
	// The CHECK rejects states outside the enum.
	if _, err := db2.Exec(`UPDATE job SET notify_state = 'bogus' WHERE id = ?`, j.ID); err == nil {
		t.Fatal("notify_state CHECK accepted 'bogus', want rejection")
	}
}

// contains is a tiny local helper (external test package may not import the
// store package's internals).
func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
