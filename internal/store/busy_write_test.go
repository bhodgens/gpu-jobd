package store

// busy_write_test.go (package store, white-box) proves the single-writer
// pool that eliminates the intra-process SQLITE_BUSY class observed live:
// the scheduler poll loop, the probe loop, and API handlers each ran their
// own pooled SQLite connection, so N concurrent writers hit the WAL write
// lock and, once a write (or its auto-checkpoint) held it longer than the
// DSN busy_timeout, the losers surfaced SQLITE_BUSY (5) and dropped audit
// rows. Capping the pool to one connection serializes every write through a
// single handle, so intra-process writers can no longer contend.

import (
	"path/filepath"
	"sync"
	"testing"
)

// TestFilePoolIsSingleWriter: a file-backed open must cap the pool at one
// connection so all writes serialize through a single SQLite handle.
// (database/sql reports the cap via Stats().MaxOpenConnections.)
func TestFilePoolIsSingleWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "singlewriter.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q) error = %v", path, err)
	}
	defer st.Close()

	// White-box reach into the concrete store's pooled handle.
	if got := st.(*sqliteStore).db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1 (file-backed opens must be single-writer)", got)
	}
}

// TestInMemoryPoolIsSingleWriter: the :memory: path keeps its single
// connection (an in-memory database must not be dropped between calls).
func TestInMemoryPoolIsSingleWriter(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) error = %v", err)
	}
	defer st.Close()
	if got := st.(*sqliteStore).db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1", got)
	}
}

// TestConcurrentWritesNoBusy: many goroutines writing through the single
// connection must all succeed with no error. Under the old unbounded pool,
// a pileup of writers plus a held WAL lock could exceed busy_timeout and
// surface SQLITE_BUSY, silently dropping an audit row.
func TestConcurrentWritesNoBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q) error = %v", path, err)
	}
	defer st.Close()
	if _, err := st.UpsertHost(mkHostBusy("gpu-box-1")); err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}

	const n = 200
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = st.AddEvent(Event{
				Ts: int64(i), Actor: "t", Type: "probe_result",
				EntityType: "host", EntityID: 1,
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent AddEvent[%d] error = %v, want nil (single-writer must never surface SQLITE_BUSY)", i, err)
		}
	}
	events, err := st.EventsFor("host", 1)
	if err != nil {
		t.Fatalf("EventsFor error = %v", err)
	}
	if len(events) != n {
		t.Fatalf("EventsFor count = %d, want %d (no audit row may be dropped)", len(events), n)
	}
}

// mkHostBusy is a local host fixture (the external package's mkHost is not
// reachable from a white-box test).
func mkHostBusy(name string) Host {
	return Host{
		Name:           name,
		SSHTarget:      "user@" + name,
		SSHPort:        22,
		Tags:           []string{"gpu"},
		ProbeIntervalS: 60,
		State:          "up",
	}
}
