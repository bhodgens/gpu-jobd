package store

// leases.go implements the lease and fence methods of contract C1
// (leaf 02-store, task T4).

import (
	"database/sql"
	"fmt"
	"time"
)

// ---------------------------------------------------------------- lease

const leaseCols = `id, holder, device_ids, tags, acquired_at, released_at, expires_at, last_activity_at, state`

func scanLease(row rowScanner) (*Lease, error) {
	var l Lease
	var deviceIDs, tags string
	var releasedAt, expiresAt, lastActivity sql.NullInt64
	if err := row.Scan(&l.ID, &l.Holder, &deviceIDs, &tags, &l.AcquiredAt,
		&releasedAt, &expiresAt, &lastActivity, &l.State); err != nil {
		return nil, err
	}
	l.DeviceIDs = unmarshalStrings(deviceIDs)
	l.Tags = unmarshalStrings(tags)
	if releasedAt.Valid {
		v := releasedAt.Int64
		l.ReleasedAt = &v
	}
	if expiresAt.Valid {
		v := expiresAt.Int64
		l.ExpiresAt = &v
	}
	if lastActivity.Valid {
		v := lastActivity.Int64
		l.LastActivityAt = &v
	}
	return &l, nil
}

func (s *sqliteStore) CreateLease(l Lease) (int64, error) {
	deviceIDs, err := marshalJSONCol(l.DeviceIDs)
	if err != nil {
		return 0, err
	}
	tags, err := marshalJSONCol(l.Tags)
	if err != nil {
		return 0, err
	}
	state := l.State
	if state == "" {
		state = "held"
	}
	// Brief T: a fresh lease starts with activity evidence at acquisition
	// time (the idle clock begins at acquire). An explicit LastActivityAt
	// on the incoming struct round-trips instead.
	lastActivity := l.AcquiredAt
	if l.LastActivityAt != nil {
		lastActivity = *l.LastActivityAt
	}
	res, err := s.execRetry(`INSERT INTO lease (holder, device_ids, tags, acquired_at, released_at, expires_at, last_activity_at, state)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		l.Holder, deviceIDs, tags, l.AcquiredAt, l.ReleasedAt, l.ExpiresAt, lastActivity, state)
	if err != nil {
		return 0, fmt.Errorf("store: CreateLease: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: CreateLease: last insert id: %w", err)
	}
	return id, nil
}

func (s *sqliteStore) ReleaseLease(id int64, to string, ts int64) error {
	res, err := s.execRetry(`UPDATE lease SET state = ?, released_at = ?
		WHERE id = ? AND state = 'held'`, to, ts, id)
	if err != nil {
		return fmt.Errorf("store: ReleaseLease(%d): %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: ReleaseLease(%d): lease not held", id)
	}
	return nil
}

// SetLeaseExpiry stamps/updates the TTL on a lease. Unknown id -> error.
func (s *sqliteStore) SetLeaseExpiry(leaseID int64, expiresAt int64) error {
	res, err := s.execRetry(`UPDATE lease SET expires_at = ? WHERE id = ?`, expiresAt, leaseID)
	if err != nil {
		return fmt.Errorf("store: SetLeaseExpiry(%d): %w", leaseID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: SetLeaseExpiry(%d): lease not found", leaseID)
	}
	return nil
}

// TouchLease stamps lease.last_activity_at = ts — the keepalive evidence
// sink for brief T (explicit renew, running-job intersection, or probe
// device usage). The scheduler only calls it when the stamp actually
// changes, so an idle-but-alive lease does not rewrite the row every tick.
// Unknown id -> error.
func (s *sqliteStore) TouchLease(leaseID int64, ts int64) error {
	res, err := s.execRetry(`UPDATE lease SET last_activity_at = ? WHERE id = ?`, ts, leaseID)
	if err != nil {
		return fmt.Errorf("store: TouchLease(%d): %w", leaseID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: TouchLease(%d): lease not found", leaseID)
	}
	return nil
}

// ExpireLeases transitions every held lease whose TTL is strictly in the
// past (expires_at < now; expires_at == now is NOT expired) to 'expired',
// stamping released_at = now, and returns the expired lease ids. Expired
// leases drop out of ActiveLeases, freeing their devices for admission.
func (s *sqliteStore) ExpireLeases(now int64) ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM lease
		WHERE state = 'held' AND expires_at IS NOT NULL AND expires_at < ?
		ORDER BY id`, now)
	if err != nil {
		return nil, fmt.Errorf("store: ExpireLeases: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: ExpireLeases scan: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: ExpireLeases rows: %w", err)
	}
	for _, id := range ids {
		// Held-only CAS: a concurrent ReleaseLease wins and this sweep skips it.
		res, err := s.execRetry(`UPDATE lease SET state = 'expired', released_at = ?
			WHERE id = ? AND state = 'held'`, now, id)
		if err != nil {
			return nil, fmt.Errorf("store: ExpireLeases(%d): %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// No longer held between SELECT and UPDATE: not an expiry this sweep.
			continue
		}
	}
	return ids, nil
}

func (s *sqliteStore) ActiveLeases() ([]Lease, error) {
	rows, err := s.db.Query(`SELECT ` + leaseCols + ` FROM lease
		WHERE state = 'held' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: ActiveLeases: %w", err)
	}
	defer rows.Close()
	var out []Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			return nil, fmt.Errorf("store: ActiveLeases scan: %w", err)
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ListLeases returns leases filtered by state (” = wildcard: held,
// released, revoked, expired — the full history the lease list route and
// SPA panel render). Id order, matching ActiveLeases.
func (s *sqliteStore) ListLeases(state string) ([]Lease, error) {
	q := `SELECT ` + leaseCols + ` FROM lease`
	args := []any{}
	if state != "" {
		q += ` WHERE state = ?`
		args = append(args, state)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: ListLeases: %w", err)
	}
	defer rows.Close()
	var out []Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			return nil, fmt.Errorf("store: ListLeases scan: %w", err)
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- fence

const fenceCols = `id, device_ids, reason, actor, created_at, until, cleared_at, state`

func scanFence(row rowScanner) (*Fence, error) {
	var f Fence
	var deviceIDs string
	var createdAt, until, clearedAt sql.NullInt64
	if err := row.Scan(&f.ID, &deviceIDs, &f.Reason, &f.Actor, &createdAt,
		&until, &clearedAt, &f.State); err != nil {
		return nil, err
	}
	f.DeviceIDs = unmarshalStrings(deviceIDs)
	if createdAt.Valid {
		v := createdAt.Int64
		f.CreatedAt = &v
	}
	if until.Valid {
		v := until.Int64
		f.Until = &v
	}
	if clearedAt.Valid {
		v := clearedAt.Int64
		f.ClearedAt = &v
	}
	return &f, nil
}

func (s *sqliteStore) SetFence(f Fence) (int64, error) {
	deviceIDs, err := marshalJSONCol(f.DeviceIDs)
	if err != nil {
		return 0, err
	}
	state := f.State
	if state == "" {
		state = "active"
	}
	createdAt := f.CreatedAt
	if createdAt == nil {
		now := time.Now().Unix()
		createdAt = &now
	}
	res, err := s.execRetry(`INSERT INTO fence (device_ids, reason, actor, created_at, until, cleared_at, state)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		deviceIDs, f.Reason, f.Actor, createdAt, f.Until, f.ClearedAt, state)
	if err != nil {
		return 0, fmt.Errorf("store: SetFence: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: SetFence: last insert id: %w", err)
	}
	return id, nil
}

// insertEventTx appends an audit event within an open transaction (the
// store owns the event table; callers that already run in a tx use this
// instead of AddEvent so the row commits atomically with its state change).
func insertEventTx(tx *sql.Tx, ts int64, actor, typ, entityType string, entityID int64, detail map[string]any) error {
	d, err := marshalJSONCol(detail)
	if err != nil {
		return err
	}
	if actor == "" {
		actor = "store"
	}
	if _, err := tx.Exec(`INSERT INTO event (ts, actor, type, entity_type, entity_id, detail)
		VALUES (?, ?, ?, ?, ?, ?)`, ts, actor, typ, entityType, entityID, d); err != nil {
		return fmt.Errorf("store: event(%s): %w", typ, err)
	}
	return nil
}

// ClearFence lifts the fence with the given id and records a fence_cleared
// audit event atomically (actor 'store' for the event row; the fence's own
// actor is in the fence record).
func (s *sqliteStore) ClearFence(id int64, ts int64) error {
	err := s.txRetry(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE fence SET state = 'cleared', cleared_at = ?
			WHERE id = ? AND state = 'active'`, ts, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("fence not active")
		}
		if err := insertEventTx(tx, ts, "store", "fence_cleared", "fence", id,
			map[string]any{"fence_id": id, "reason": "cleared"}); err != nil {
			return fmt.Errorf("event: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("store: ClearFence(%d): %w", id, err)
	}
	return nil
}

// ExpireFences transitions every active timed fence whose until is
// strictly in the past (until < now; until == now is NOT expired) to
// 'cleared', stamping cleared_at = now and recording a fence_cleared
// event (actor 'store', detail notes the auto-expiry). Fences with
// until IS NULL are manual and never expire here. Returns the expired
// fence ids. Called from the scheduler's PollOnce tick so ActiveFences
// stays truthful without an interface signature change.
func (s *sqliteStore) ExpireFences(now int64) ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM fence
		WHERE state = 'active' AND until IS NOT NULL AND until < ?
		ORDER BY id`, now)
	if err != nil {
		return nil, fmt.Errorf("store: ExpireFences: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: ExpireFences scan: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: ExpireFences rows: %w", err)
	}
	for _, id := range ids {
		// Active-only CAS: a concurrent ClearFence wins and this sweep skips
		// it. txRetry re-runs the whole transaction only on SQLITE_BUSY, so
		// a CAS miss never re-executes and double-stamps nothing.
		err := s.txRetry(func(tx *sql.Tx) error {
			res, err := tx.Exec(`UPDATE fence SET state = 'cleared', cleared_at = ?
				WHERE id = ? AND state = 'active'`, now, id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return errSkipCAS // sentinel: already cleared by someone else
			}
			return insertEventTx(tx, now, "store", "fence_cleared", "fence", id,
				map[string]any{"fence_id": id, "reason": "expired", "until_expired": true})
		})
		if err != nil && err != errSkipCAS {
			return nil, fmt.Errorf("store: ExpireFences(%d): %w", id, err)
		}
	}
	return ids, nil
}

func (s *sqliteStore) ActiveFences() ([]Fence, error) {
	rows, err := s.db.Query(`SELECT ` + fenceCols + ` FROM fence
		WHERE state = 'active' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: ActiveFences: %w", err)
	}
	defer rows.Close()
	var out []Fence
	for rows.Next() {
		f, err := scanFence(rows)
		if err != nil {
			return nil, fmt.Errorf("store: ActiveFences scan: %w", err)
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

// AllFences returns fences filtered by state (” = wildcard: active and
// cleared — the full history the fence list route and SPA panel render).
// Id order, matching ActiveFences.
func (s *sqliteStore) AllFences(state string) ([]Fence, error) {
	q := `SELECT ` + fenceCols + ` FROM fence`
	args := []any{}
	if state != "" {
		q += ` WHERE state = ?`
		args = append(args, state)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: AllFences: %w", err)
	}
	defer rows.Close()
	var out []Fence
	for rows.Next() {
		f, err := scanFence(rows)
		if err != nil {
			return nil, fmt.Errorf("store: AllFences scan: %w", err)
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}
