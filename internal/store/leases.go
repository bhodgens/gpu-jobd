package store

// leases.go implements the lease and fence methods of contract C1
// (leaf 02-store, task T4).

import (
	"database/sql"
	"fmt"
	"time"
)

// ---------------------------------------------------------------- lease

const leaseCols = `id, holder, device_ids, tags, acquired_at, released_at, state`

func scanLease(row rowScanner) (*Lease, error) {
	var l Lease
	var deviceIDs, tags string
	var releasedAt sql.NullInt64
	if err := row.Scan(&l.ID, &l.Holder, &deviceIDs, &tags, &l.AcquiredAt,
		&releasedAt, &l.State); err != nil {
		return nil, err
	}
	l.DeviceIDs = unmarshalStrings(deviceIDs)
	l.Tags = unmarshalStrings(tags)
	if releasedAt.Valid {
		v := releasedAt.Int64
		l.ReleasedAt = &v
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
	res, err := s.db.Exec(`INSERT INTO lease (holder, device_ids, tags, acquired_at, released_at, state)
		VALUES (?, ?, ?, ?, ?, ?)`,
		l.Holder, deviceIDs, tags, l.AcquiredAt, l.ReleasedAt, state)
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
	res, err := s.db.Exec(`UPDATE lease SET state = ?, released_at = ?
		WHERE id = ? AND state = 'held'`, to, ts, id)
	if err != nil {
		return fmt.Errorf("store: ReleaseLease(%d): %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: ReleaseLease(%d): lease not held", id)
	}
	return nil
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
	res, err := s.db.Exec(`INSERT INTO fence (device_ids, reason, actor, created_at, until, cleared_at, state)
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

func (s *sqliteStore) ClearFence(id int64, ts int64) error {
	res, err := s.db.Exec(`UPDATE fence SET state = 'cleared', cleared_at = ?
		WHERE id = ? AND state = 'active'`, ts, id)
	if err != nil {
		return fmt.Errorf("store: ClearFence(%d): %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: ClearFence(%d): fence not active", id)
	}
	return nil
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
