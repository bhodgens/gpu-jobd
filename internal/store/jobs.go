package store

// jobs.go implements the job methods of contract C1
// (leaf 02-store, tasks T2 and T3).

import (
	"database/sql"
	"fmt"
)

const jobCols = `id, idempotency_key, queue, requirements, command, is_shell,
	submitter, priority, est_duration_s, signature, not_before, depends_on,
	may_preempt_tags, deadline_s, last_beat_at, stall_after_s, state, host_id,
	device_ids, remote_pid, log_path, exit_code, started_at, ended_at,
	queued_at, created_at`

// scanJob scans one job row. command/device_ids/may_preempt_tags are JSON
// columns; requirements is a JSON object.
func scanJob(row rowScanner) (*Job, error) {
	var j Job
	var idemKey, reqJSON, cmdJSON, mayPreempt, deviceIDs string
	var isShell int
	var estDur, notBefore, dependsOn, deadline, lastBeat, stallAfter sql.NullInt64
	var hostID sql.NullInt64
	var remotePID sql.NullInt64
	var exitCode sql.NullInt64
	var startedAt, endedAt sql.NullInt64

	if err := row.Scan(&j.ID, &idemKey, &j.Queue, &reqJSON, &cmdJSON, &isShell,
		&j.Submitter, &j.Priority, &estDur, &j.Signature, &notBefore, &dependsOn,
		&mayPreempt, &deadline, &lastBeat, &stallAfter, &j.State, &hostID,
		&deviceIDs, &remotePID,
		&j.LogPath, &exitCode, &startedAt, &endedAt, &j.QueuedAt, &j.CreatedAt); err != nil {
		return nil, err
	}

	j.IdempotencyKey = idemKey
	j.Req = unmarshalRequirements(reqJSON)
	j.Command = unmarshalStrings(cmdJSON)
	j.IsShell = isShell != 0
	if estDur.Valid {
		v := estDur.Int64
		j.EstDurationS = &v
	}
	if notBefore.Valid {
		v := notBefore.Int64
		j.NotBefore = &v
	}
	if dependsOn.Valid {
		v := dependsOn.Int64
		j.DependsOn = &v
	}
	if deadline.Valid {
		v := deadline.Int64
		j.DeadlineS = &v
	}
	if lastBeat.Valid {
		v := lastBeat.Int64
		j.LastBeatAt = &v
	}
	if stallAfter.Valid {
		v := stallAfter.Int64
		j.StallAfterS = &v
	}
	if hostID.Valid {
		v := hostID.Int64
		j.HostID = &v
	}
	j.DeviceIDs = unmarshalStrings(deviceIDs)
	if remotePID.Valid {
		v := int(remotePID.Int64)
		j.RemotePID = &v
	}
	if exitCode.Valid {
		v := int(exitCode.Int64)
		j.ExitCode = &v
	}
	if startedAt.Valid {
		v := startedAt.Int64
		j.StartedAt = &v
	}
	if endedAt.Valid {
		v := endedAt.Int64
		j.EndedAt = &v
	}
	j.MayPreemptTags = unmarshalStrings(mayPreempt)
	return &j, nil
}

func (s *sqliteStore) CreateJob(j Job) (int64, error) {
	// Idempotency: an existing row with the same idempotency_key returns its
	// EXISTING id and touches nothing.
	if j.IdempotencyKey != "" {
		var existing int64
		err := s.db.QueryRow(`SELECT id FROM job WHERE idempotency_key = ?`,
			j.IdempotencyKey).Scan(&existing)
		if err == nil {
			return existing, nil
		}
		if err != sql.ErrNoRows {
			return 0, fmt.Errorf("store: CreateJob: idempotency lookup: %w", err)
		}
	}

	reqJSON, err := marshalJSONCol(j.Req)
	if err != nil {
		return 0, err
	}
	cmdJSON, err := marshalJSONCol(j.Command)
	if err != nil {
		return 0, err
	}
	mayPreempt, err := marshalJSONCol(j.MayPreemptTags)
	if err != nil {
		return 0, err
	}
	deviceIDs, err := marshalJSONCol(j.DeviceIDs)
	if err != nil {
		return 0, err
	}

	var idemKey any
	if j.IdempotencyKey != "" {
		idemKey = j.IdempotencyKey
	}
	priority := j.Priority
	if priority == "" {
		priority = "normal"
	}
	queue := j.Queue
	if queue == "" {
		queue = "gpu"
	}
	state := j.State
	if state == "" {
		state = "queued"
	}
	var estDur, notBefore, dependsOn, deadline, hostID, remotePID, exitCode, startedAt, endedAt any
	var lastBeat, stallAfter any
	if j.EstDurationS != nil {
		estDur = *j.EstDurationS
	}
	if j.NotBefore != nil {
		notBefore = *j.NotBefore
	}
	if j.DependsOn != nil {
		dependsOn = *j.DependsOn
	}
	if j.DeadlineS != nil {
		deadline = *j.DeadlineS
	}
	if j.LastBeatAt != nil {
		lastBeat = *j.LastBeatAt
	}
	if j.StallAfterS != nil {
		stallAfter = *j.StallAfterS
	}
	if j.HostID != nil {
		hostID = *j.HostID
	}
	if j.RemotePID != nil {
		remotePID = *j.RemotePID
	}
	if j.ExitCode != nil {
		exitCode = *j.ExitCode
	}
	if j.StartedAt != nil {
		startedAt = *j.StartedAt
	}
	if j.EndedAt != nil {
		endedAt = *j.EndedAt
	}

	// Priority sets the INITIAL position only (docs/data-model.md:
	// "Priorities set initial position; they never reorder a live
	// queue"). queued_at is the FIFO key, so at submit time:
	//   high   -> one slot ahead of the frontmost existing normal job
	//   low    -> one slot behind the rearmost existing normal job
	//   normal -> the caller-provided queued_at, untouched.
	// With no normal jobs queued in the queue the caller's queued_at
	// stands. Best-effort: the bound read and insert are not serialized
	// against a concurrent submit (single-writer sqlite keeps this safe
	// in practice for v1).
	if j.Priority == "high" || j.Priority == "low" {
		queuedAt := j.QueuedAt
		var bound sql.NullInt64
		col := "MAX"
		if j.Priority == "high" {
			col = "MIN"
		}
		if err := s.db.QueryRow(`SELECT `+col+`(queued_at) FROM job
			WHERE queue = ? AND state = 'queued' AND priority = 'normal'`,
			queue).Scan(&bound); err != nil {
			return 0, fmt.Errorf("store: CreateJob: priority bound: %w", err)
		}
		if bound.Valid {
			if j.Priority == "high" {
				queuedAt = bound.Int64 - 1
			} else {
				queuedAt = bound.Int64 + 1
			}
		}
		j.QueuedAt = queuedAt
	}

	res, err := s.db.Exec(`INSERT INTO job
		(idempotency_key, queue, requirements, command, is_shell, submitter,
		 priority, est_duration_s, signature, not_before, depends_on,
		 may_preempt_tags, deadline_s, last_beat_at, stall_after_s, state,
		 host_id, device_ids, remote_pid,
		 log_path, exit_code, started_at, ended_at, queued_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		idemKey, queue, reqJSON, cmdJSON, boolInt(j.IsShell), j.Submitter,
		priority, estDur, j.Signature, notBefore, dependsOn,
		mayPreempt, deadline, lastBeat, stallAfter, state, hostID, deviceIDs, remotePID,
		j.LogPath, exitCode, startedAt, endedAt, j.QueuedAt, j.CreatedAt)
	if err != nil {
		return 0, fmt.Errorf("store: CreateJob: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: CreateJob: last insert id: %w", err)
	}
	return id, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *sqliteStore) GetJob(id int64) (*Job, error) {
	j, err := scanJob(s.db.QueryRow(`SELECT `+jobCols+` FROM job WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("store: GetJob(%d): not found", id)
	}
	return j, err
}

func (s *sqliteStore) ListJobs(state, queue string) ([]Job, error) {
	q := `SELECT ` + jobCols + ` FROM job WHERE 1=1`
	args := []any{}
	if state != "" {
		q += ` AND state = ?`
		args = append(args, state)
	}
	if queue != "" {
		q += ` AND queue = ?`
		args = append(args, queue)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: ListJobs: %w", err)
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("store: ListJobs scan: %w", err)
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

func (s *sqliteStore) QueueFront(queue string) ([]Job, error) {
	rows, err := s.db.Query(`SELECT `+jobCols+` FROM job
		WHERE state = 'queued' AND queue = ?
		ORDER BY queued_at ASC, id ASC`, queue)
	if err != nil {
		return nil, fmt.Errorf("store: QueueFront(%q): %w", queue, err)
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("store: QueueFront(%q) scan: %w", queue, err)
		}
		out = append(out, *j) // value copy: safe to iterate across mutations
	}
	return out, rows.Err()
}

// TransitionJob performs a CAS state transition: a single UPDATE ... WHERE
// state = from. Zero rows affected means the job was not in `from` -> error,
// with no side effects. On success the mutators are applied to the freshly
// read row and the mutated fields persisted, all in one transaction.
func (s *sqliteStore) TransitionJob(id int64, from, to string, ts int64, mutators ...func(*Job)) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: TransitionJob(%d): begin: %w", id, err)
	}
	defer tx.Rollback()

	res, err := tx.Exec(`UPDATE job SET state = ? WHERE id = ? AND state = ?`, to, id, from)
	if err != nil {
		return fmt.Errorf("store: TransitionJob(%d): %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: TransitionJob(%d): rows affected: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("store: TransitionJob(%d): CAS failed: state != %q", id, from)
	}

	if len(mutators) > 0 {
		j, err := scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM job WHERE id = ?`, id))
		if err != nil {
			return fmt.Errorf("store: TransitionJob(%d): reload: %w", id, err)
		}
		for _, m := range mutators {
			m(j)
		}
		reqJSON, err := marshalJSONCol(j.Req)
		if err != nil {
			return err
		}
		cmdJSON, err := marshalJSONCol(j.Command)
		if err != nil {
			return err
		}
		mayPreempt, err := marshalJSONCol(j.MayPreemptTags)
		if err != nil {
			return err
		}
		deviceIDs, err := marshalJSONCol(j.DeviceIDs)
		if err != nil {
			return err
		}
		var remotePID, exitCode, startedAt, endedAt, hostID any
		if j.RemotePID != nil {
			remotePID = *j.RemotePID
		}
		if j.ExitCode != nil {
			exitCode = *j.ExitCode
		}
		if j.StartedAt != nil {
			startedAt = *j.StartedAt
		}
		if j.EndedAt != nil {
			endedAt = *j.EndedAt
		}
		if j.HostID != nil {
			hostID = *j.HostID
		}
		if _, err := tx.Exec(`UPDATE job SET
				requirements = ?, command = ?, is_shell = ?, priority = ?,
				est_duration_s = ?, signature = ?, not_before = ?, depends_on = ?,
				may_preempt_tags = ?, deadline_s = ?, last_beat_at = ?,
				stall_after_s = ?, host_id = ?, device_ids = ?,
				remote_pid = ?, log_path = ?, exit_code = ?, started_at = ?,
				ended_at = ?
			WHERE id = ?`,
			reqJSON, cmdJSON, boolInt(j.IsShell), j.Priority,
			j.EstDurationS, j.Signature, j.NotBefore, j.DependsOn,
			mayPreempt, j.DeadlineS, j.LastBeatAt, j.StallAfterS, hostID, deviceIDs,
			remotePID, j.LogPath, exitCode, startedAt, endedAt,
			id); err != nil {
			return fmt.Errorf("store: TransitionJob(%d): persist mutators: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: TransitionJob(%d): commit: %w", id, err)
	}
	return nil
}

// Beat records a progress heartbeat for a job: updates last_beat_at only
// (the progress file on the target is untouched). Unknown id -> error.
func (s *sqliteStore) Beat(jobID int64, ts int64) error {
	res, err := s.db.Exec(`UPDATE job SET last_beat_at = ? WHERE id = ?`, ts, jobID)
	if err != nil {
		return fmt.Errorf("store: Beat(%d): %w", jobID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: Beat(%d): job not found", jobID)
	}
	return nil
}

// Reorder moves jobID to the given 1-based position within its queue by
// rewriting queued_at, and records a job_reordered event with actor/from/to.
func (s *sqliteStore) Reorder(jobID, position int64, actor string, ts int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: Reorder(%d): begin: %w", jobID, err)
	}
	defer tx.Rollback()

	var queue string
	err = tx.QueryRow(`SELECT queue FROM job WHERE id = ?`, jobID).Scan(&queue)
	if err == sql.ErrNoRows {
		return fmt.Errorf("store: Reorder(%d): job not found", jobID)
	}
	if err != nil {
		return fmt.Errorf("store: Reorder(%d): %w", jobID, err)
	}

	// Current queue order (FIFO: queued_at, id).
	rows, err := tx.Query(`SELECT id FROM job
		WHERE queue = ? AND state = 'queued'
		ORDER BY queued_at ASC, id ASC`, queue)
	if err != nil {
		return fmt.Errorf("store: Reorder(%d): list queue: %w", jobID, err)
	}
	var order []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("store: Reorder(%d): scan queue: %w", jobID, err)
		}
		order = append(order, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: Reorder(%d): queue rows: %w", jobID, err)
	}

	cur := -1
	for i, id := range order {
		if id == jobID {
			cur = i
			break
		}
	}
	if cur < 0 {
		return fmt.Errorf("store: Reorder(%d): job not queued in %q", jobID, queue)
	}
	oldPos := int64(cur + 1)

	// Move the job to its new position (1-based).
	order = append(order[:cur], order[cur+1:]...)
	if position < 1 {
		position = 1
	}
	if position > int64(len(order))+1 {
		position = int64(len(order)) + 1
	}
	idx := int(position) - 1
	order = append(order[:idx], append([]int64{jobID}, order[idx:]...)...)

	// Re-stamp the whole queued set with strictly increasing queued_at
	// values anchored below the previous minimum so no tie with old stamps
	// can reorder anything outside this queue view.
	var minQ int64
	if err := tx.QueryRow(`SELECT COALESCE(MIN(queued_at), 0) FROM job
		WHERE queue = ? AND state = 'queued'`, queue).Scan(&minQ); err != nil {
		return fmt.Errorf("store: Reorder(%d): queue bounds: %w", jobID, err)
	}
	base := minQ - int64(len(order))
	for i, id := range order {
		if _, err := tx.Exec(`UPDATE job SET queued_at = ? WHERE id = ?`,
			base+int64(i), id); err != nil {
			return fmt.Errorf("store: Reorder(%d): restamp %d: %w", jobID, id, err)
		}
	}

	detail, err := marshalJSONCol(map[string]any{
		"actor": actor,
		"from":  oldPos,
		"to":    position,
		"queue": queue,
	})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO event (ts, actor, type, entity_type, entity_id, detail)
		VALUES (?, ?, 'job_reordered', 'job', ?, ?)`, ts, actor, jobID, detail); err != nil {
		return fmt.Errorf("store: Reorder(%d): event: %w", jobID, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: Reorder(%d): commit: %w", jobID, err)
	}
	return nil
}
