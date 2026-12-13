package store

// retry.go — belt-and-braces SQLITE_BUSY retry (brief H, problem 1).
//
// WAL-mode SQLite returns SQLITE_BUSY immediately on writer-vs-writer
// contention; busy_timeout only absorbs reader-vs-writer and blocked
// checkpoint stalls. store.Open caps the pool at one connection so
// in-process writers serialize through a single handle, but an external
// writer (another jobd process, a backup tool) or a stalled auto-checkpoint
// can still fail a statement with 'database is locked'. retryBusy re-runs
// just such a statement a few times with a small linear backoff before the
// error surfaces to callers.
//
// Only SQLITE_BUSY-class errors are retried. Everything else — including
// CAS misses surfaced as plain errors — returns immediately, so a retry
// never re-executes a write that already took effect.

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

const (
	// busyRetryAttempts is the total number of tries (initial + retries).
	busyRetryAttempts = 5
	// busyRetryBackoff is the linear backoff step: attempt n sleeps
	// n*busyRetryBackoff before the next try.
	busyRetryBackoff = 50 * time.Millisecond
)

// isBusyErr reports whether err carries the SQLITE_BUSY/SQLITE_LOCKED
// 'database is locked' class (the modernc driver surfaces the sqlite text;
// error codes are not unwrapped into a typed error).
func isBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database is busy")
}

// retryBusy runs op up to busyRetryAttempts times, sleeping
// (attempt-1)*busyRetryBackoff before each retry (linear 50/100/150/200ms).
// A nil result or a non-BUSY error returns immediately; if every attempt
// hits BUSY, the final error is surfaced with the caller's own wrapping.
func retryBusy(op func() error) error {
	var err error
	for attempt := 1; attempt <= busyRetryAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(time.Duration(attempt-1) * busyRetryBackoff)
		}
		err = op()
		if err == nil || !isBusyErr(err) {
			return err
		}
	}
	return err
}

// errSkipCAS is a sentinel a txRetry body returns to signal "someone else
// already made this transition; skip silently". retryBusy passes it through
// un-retried (not a BUSY error); the caller treats it as a no-op.
var errSkipCAS = errors.New("store: CAS skipped")

// execRetry is s.db.Exec wrapped in retryBusy.
func (s *sqliteStore) execRetry(query string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := retryBusy(func() error {
		var execErr error
		res, execErr = s.db.Exec(query, args...)
		return execErr
	})
	return res, err
}

// queryRowRetry runs a single-row query under retryBusy; scanFn applies the
// row. database/sql defers QueryRow errors to Scan, so the scan must live
// inside the retried closure for a BUSY failure to actually re-issue.
func (s *sqliteStore) queryRowRetry(scanFn func(*sql.Row) error, query string, args ...any) error {
	return retryBusy(func() error {
		return scanFn(s.db.QueryRow(query, args...))
	})
}

// txRetry runs fn inside one transaction and retries the WHOLE transaction
// while it fails with SQLITE_BUSY (Begin, any statement, or Commit). fn
// must not retain tx past its return and must surface every BUSY-class
// error unchanged (its own %w wrapping keeps the text). Non-BUSY errors —
// CAS misses included — abort without retry, so committed-visible state is
// never double-applied.
func (s *sqliteStore) txRetry(fn func(tx *sql.Tx) error) error {
	return retryBusy(func() error {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback() // no-op after Commit
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	})
}
