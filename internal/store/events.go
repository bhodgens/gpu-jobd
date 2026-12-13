package store

// events.go implements the event log and duration median methods of
// contract C1 (leaf 02-store, task T5).

import (
	"fmt"
)

// ---------------------------------------------------------------- events

func (s *sqliteStore) AddEvent(e Event) error {
	detail, err := marshalJSONCol(e.Detail)
	if err != nil {
		return fmt.Errorf("store: AddEvent(%s): %w", e.Type, err)
	}
	actor := e.Actor
	if actor == "" {
		actor = "system"
	}
	if _, err := s.execRetry(`INSERT INTO event (ts, actor, type, entity_type, entity_id, detail)
		VALUES (?, ?, ?, ?, ?, ?)`,
		e.Ts, actor, e.Type, e.EntityType, e.EntityID, detail); err != nil {
		return fmt.Errorf("store: AddEvent(%s): %w", e.Type, err)
	}
	return nil
}

const eventCols = `id, ts, actor, type, entity_type, entity_id, detail`

func scanEvent(row rowScanner) (*Event, error) {
	var e Event
	var detail string
	if err := row.Scan(&e.ID, &e.Ts, &e.Actor, &e.Type, &e.EntityType, &e.EntityID,
		&detail); err != nil {
		return nil, err
	}
	e.Detail = unmarshalDetail(detail)
	return &e, nil
}

func (s *sqliteStore) EventsFor(entityType string, entityID int64) ([]Event, error) {
	rows, err := s.db.Query(`SELECT `+eventCols+` FROM event
		WHERE entity_type = ? AND entity_id = ? ORDER BY id ASC`, entityType, entityID)
	if err != nil {
		return nil, fmt.Errorf("store: EventsFor(%s,%d): %w", entityType, entityID, err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("store: EventsFor(%s,%d) scan: %w", entityType, entityID, err)
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- durations

func (s *sqliteStore) AddDurationSample(sig string, durS int64, jobID int64, ts int64) error {
	var jobRef any
	if jobID != 0 {
		jobRef = jobID
	}
	if _, err := s.execRetry(`INSERT INTO duration_sample (signature, duration_s, job_id, completed_at)
		VALUES (?, ?, ?, ?)`, sig, durS, jobRef, ts); err != nil {
		return fmt.Errorf("store: AddDurationSample(%q): %w", sig, err)
	}
	return nil
}

// DurationMedian returns the median duration_s across samples for sig.
// Odd count: middle element. Even count: average of the two middle elements.
// Unknown signature: (nil, nil).
func (s *sqliteStore) DurationMedian(sig string) (*float64, error) {
	rows, err := s.db.Query(`SELECT duration_s FROM duration_sample
		WHERE signature = ? ORDER BY duration_s ASC`, sig)
	if err != nil {
		return nil, fmt.Errorf("store: DurationMedian(%q): %w", sig, err)
	}
	defer rows.Close()
	var vals []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("store: DurationMedian(%q) scan: %w", sig, err)
		}
		vals = append(vals, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: DurationMedian(%q) rows: %w", sig, err)
	}
	if len(vals) == 0 {
		return nil, nil
	}
	var med float64
	n := len(vals)
	if n%2 == 1 {
		med = float64(vals[n/2])
	} else {
		med = (float64(vals[n/2-1]) + float64(vals[n/2])) / 2
	}
	return &med, nil
}
