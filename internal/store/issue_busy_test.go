package store

// issue_busy_test.go (brief H, problem 1): WAL-mode SQLite returns
// SQLITE_BUSY immediately on writer-vs-writer contention, and the file-DB
// opens used to run on a multi-connection pool, so ServeLoop ticks and API
// handlers wrote concurrently and surfaced 'database is locked'. The fix is
// a single-connection pool (Open caps MaxOpenConns) plus the retryBusy
// belt-and-braces wrappers. These tests hammer the fixed configuration and
// pin the retry helper's semantics.

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestBusyHammerNoLockedErrors: 20 goroutines interleaving AddEvent and
// CreateJob on a FILE-backed db (the production shape that hit SQLITE_BUSY
// live) must surface zero 'database is locked' errors to callers.
func TestBusyHammerNoLockedErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hammer.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q) error = %v", path, err)
	}
	defer st.Close()

	if _, err := st.UpsertHost(Host{
		Name: "busy-box", SSHTarget: "u@busy-box", SSHPort: 22,
		Tags: []string{"gpu"}, State: "up",
	}); err != nil {
		t.Fatalf("UpsertHost error = %v", err)
	}

	const (
		goroutines = 20
		perG       = 10
	)
	var locked atomic.Int64
	var failed atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				if err := st.AddEvent(Event{
					Ts: int64(g*1000 + i), Actor: "hammer", Type: "probe_result",
					EntityType: "job", EntityID: int64(g),
				}); err != nil {
					failed.Add(1)
					if strings.Contains(err.Error(), "database is locked") {
						locked.Add(1)
					}
				}
				if _, err := st.CreateJob(Job{
					IdempotencyKey: fmt.Sprintf("hammer-%d-%d", g, i),
					Queue:          "gpu",
					Command:        []string{"true"},
					Submitter:      "hammer",
					Priority:       "normal",
					QueuedAt:       int64(g*1000 + i),
					CreatedAt:      int64(g*1000 + i),
				}); err != nil {
					failed.Add(1)
					if strings.Contains(err.Error(), "database is locked") {
						locked.Add(1)
					}
				}
			}
		}(g)
	}
	wg.Wait()

	if locked.Load() != 0 {
		t.Fatalf("%d 'database is locked' errors surfaced, want 0 (single-writer pool + retryBusy must absorb writer contention)", locked.Load())
	}
	if failed.Load() != 0 {
		t.Fatalf("%d write calls failed overall, want 0", failed.Load())
	}

	// Nothing dropped: every event and job row landed.
	events, err := st.EventsFor("job", 1)
	if err != nil {
		t.Fatalf("EventsFor error = %v", err)
	}
	if len(events) != perG {
		t.Fatalf("EventsFor(job,1) len = %d, want %d", len(events), perG)
	}
	jobs, err := st.ListJobs("", "")
	if err != nil {
		t.Fatalf("ListJobs error = %v", err)
	}
	if len(jobs) != goroutines*perG {
		t.Fatalf("job rows = %d, want %d", len(jobs), goroutines*perG)
	}
}

// TestRetryBusyClassification: retryBusy retries BUSY-class errors up to
// the attempt budget with the final error surfaced, returns nil on a late
// success, and passes non-BUSY errors through after ONE attempt (a CAS miss
// must never re-execute the write).
func TestRetryBusyClassification(t *testing.T) {
	t.Run("recovers after transient BUSY", func(t *testing.T) {
		var calls int
		err := retryBusy(func() error {
			calls++
			if calls < 3 {
				return errors.New("sqlite: database is locked (5)")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("retryBusy error = %v, want nil after recovery", err)
		}
		if calls != 3 {
			t.Fatalf("calls = %d, want 3 (two BUSYs then success)", calls)
		}
	})

	t.Run("gives up after budget with BUSY error surfaced", func(t *testing.T) {
		var calls int
		err := retryBusy(func() error {
			calls++
			return fmt.Errorf("store: AddEvent: %w",
				errors.New("sqlite: database is locked (5)"))
		})
		if err == nil {
			t.Fatal("retryBusy error = nil, want final BUSY error")
		}
		if !strings.Contains(err.Error(), "database is locked") {
			t.Fatalf("retryBusy error = %v, want it to carry the locked text", err)
		}
		if calls != busyRetryAttempts {
			t.Fatalf("calls = %d, want %d", calls, busyRetryAttempts)
		}
	})

	t.Run("non-BUSY returns after one attempt", func(t *testing.T) {
		var calls int
		boom := errors.New("CAS failed: state != \"queued\"")
		err := retryBusy(func() error {
			calls++
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("retryBusy error = %v, want the original", err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1 (non-BUSY must not re-execute the write)", calls)
		}
	})
}

// TestFileOpenSingleConnPool: Open must cap the file DB pool at one
// connection (the serialization that removes intra-process writer clashes)
// while keeping the busy_timeout DSN pragmas.
func TestFileOpenSingleConnPool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open error = %v", err)
	}
	defer st.Close()
	if got := st.(*sqliteStore).db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1", got)
	}
}
