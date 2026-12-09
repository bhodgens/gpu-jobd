package scheduler

// cancel.go hosts the api-adjacent helpers this package exposes to the
// HTTP/CLI layers (leaf plans/v1/04-api/01-http-server.md, contract-fix
// addendum): the Cancel flow and thin accessors the Service facade needs.
// They stay thin: everything durable rides the C1 store and the existing
// AdmitOnce/PollOnce machinery.

import (
	"context"
	"fmt"
	"time"

	"gpu-jobd/internal/store"
)

// Cancel cancels jobID on behalf of actor:
//
//   - queued/admitted: CAS transition straight to canceled (the job leaves
//     its queue immediately) with a job_canceled event.
//   - running: Signal TERM through the transport, mark the job as
//     canceling, and record the event. The next PollOnce observes the
//     death (exited/gone) and settles the job to canceled instead of
//     done/failed. A KILL escalation after GraceTermS is the live-SSH
//     concern of the PollOnce loop; the Fake dies on TERM.
//   - terminal states: a conflict error (no side effects).
func (s *Scheduler) Cancel(ctx context.Context, jobID int64, actor string) error {
	if actor == "" {
		actor = "api"
	}
	j, err := s.st.GetJob(jobID)
	if err != nil {
		return fmt.Errorf("scheduler: Cancel(%d): %w", jobID, err)
	}
	now := time.Now().UTC().Unix()
	switch j.State {
	case "queued", "admitted":
		if err := s.st.TransitionJob(jobID, j.State, "canceled", now); err != nil {
			return fmt.Errorf("scheduler: Cancel(%d): %w", jobID, err)
		}
		s.cancelEvent(now, jobID, actor, j.State, nil)
		return nil
	case "running":
		if j.HostID == nil || j.RemotePID == nil {
			return fmt.Errorf("scheduler: Cancel(%d): running job missing host/pid", jobID)
		}
		refs, err := s.hostRefByID()
		if err != nil {
			return fmt.Errorf("scheduler: Cancel(%d): %w", jobID, err)
		}
		ref, ok := refs[*j.HostID]
		if !ok {
			return fmt.Errorf("scheduler: Cancel(%d): host %d unknown", jobID, *j.HostID)
		}
		if err := s.tp.Signal(ctx, ref, *j.RemotePID, "TERM"); err != nil {
			return fmt.Errorf("scheduler: Cancel(%d): signal TERM: %w", jobID, err)
		}
		s.markCanceling(jobID)
		s.cancelEvent(now, jobID, actor, "running", map[string]any{"signal": "TERM"})
		return nil
	default:
		return fmt.Errorf("scheduler: Cancel(%d): job already %s (conflict)", jobID, j.State)
	}
}

// cancelEvent records the job_canceled audit event.
func (s *Scheduler) cancelEvent(now, jobID int64, actor, fromState string, extra map[string]any) {
	detail := map[string]any{"from_state": fromState}
	for k, v := range extra {
		detail[k] = v
	}
	_ = s.st.AddEvent(store.Event{
		Ts: now, Actor: actor, Type: "job_canceled",
		EntityType: "job", EntityID: jobID, Detail: detail,
	})
}

// markCanceling records jobID as user-canceled so PollOnce settles it to
// canceled rather than done/failed.
func (s *Scheduler) markCanceling(jobID int64) {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	s.canceling[jobID] = true
}

// isCanceling reports whether jobID was user-canceled while running.
func (s *Scheduler) isCanceling(jobID int64) bool {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	return s.canceling[jobID]
}

// ReadLog reads the on-target log of jobID from offset through the
// transport (the Service facade holds no transport of its own).
func (s *Scheduler) ReadLog(ctx context.Context, jobID int64, offset int64) ([]byte, int64, error) {
	j, err := s.st.GetJob(jobID)
	if err != nil {
		return nil, 0, fmt.Errorf("scheduler: ReadLog(%d): %w", jobID, err)
	}
	if j.HostID == nil {
		return nil, 0, fmt.Errorf("scheduler: ReadLog(%d): job has no host placement", jobID)
	}
	refs, err := s.hostRefByID()
	if err != nil {
		return nil, 0, fmt.Errorf("scheduler: ReadLog(%d): %w", jobID, err)
	}
	ref, ok := refs[*j.HostID]
	if !ok {
		return nil, 0, fmt.Errorf("scheduler: ReadLog(%d): host %d unknown", jobID, *j.HostID)
	}
	return s.tp.ReadLog(ctx, ref, j.LogPath, offset)
}

// PollInterval is the configured poll cadence of the serve loop.
func (s *Scheduler) PollInterval() time.Duration {
	return time.Duration(s.opt.PollIntervalS) * time.Second
}

// ProbeInterval is the configured host-probe cadence of the serve loop.
func (s *Scheduler) ProbeInterval() time.Duration {
	return time.Duration(s.opt.ProbeIntervalS) * time.Second
}
