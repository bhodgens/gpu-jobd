package scheduler

// watchdog.go implements the deadline/stall watchdog and the lease-TTL
// sweep (brief A §2). All of it runs inside PollOnce so there is exactly
// one scheduler-driven mutation point per tick.
//
// Semantics:
//   - Deadline: running job with deadline_s where now - started_at >
//     deadline_s -> first sighting signals TERM; the job settles to
//     timed_out once the process is observed dead (Poll exited/gone) or
//     GraceTermS seconds after the TERM (then KILL, immediate transition).
//   - Stall: same TERM-then-KILL flow keyed on
//     lastActivity = max(last_beat_at, started_at) breaching stall_after_s.
//     A fresh Beat clears the breach and cancels the pending escalation.
//
// Event surface: the event-type CHECK list (rebuilt with the full emitted
// set by migration 003) stays free of one-off watchdog types: every
// watchdog signal, escalation, and terminal transition is audited as a
// store_decision event with detail
// {action: "watchdog", reason: "deadline"|"stalled", step: "term"|"kill"|"timed_out"}
// rather than a new event type. Lease expiry is audited as
// store_decision {action: "lease_expired"} on the lease entity.

import (
	"context"
	"fmt"

	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// wdPending is an in-flight watchdog escalation: TERM has been sent, the
// job is awaiting either observed death or the KILL grace deadline.
type wdPending struct {
	reason string // "deadline" | "stalled"
	termAt int64  // clock tick the TERM was sent
}

// watchdogBreach returns the breach reason for a running job at now, or ""
// when the job is within its deadline and stall thresholds. Deadline takes
// precedence when both fire.
func watchdogBreach(j *store.Job, now int64) string {
	if j.StartedAt == nil {
		return ""
	}
	if j.DeadlineS != nil && now-*j.StartedAt > *j.DeadlineS {
		return "deadline"
	}
	if j.StallAfterS != nil {
		last := *j.StartedAt
		if j.LastBeatAt != nil && *j.LastBeatAt > last {
			last = *j.LastBeatAt
		}
		if now-last > *j.StallAfterS {
			return "stalled"
		}
	}
	return ""
}

// wdEvent emits the frozen-schema store_decision watchdog event for jobID.
func (s *Scheduler) wdEvent(now, jobID int64, reason, step string) {
	s.logEvent(store.Event{
		Ts:         now,
		Actor:      "scheduler",
		Type:       "store_decision",
		EntityType: "job",
		EntityID:   jobID,
		Detail: map[string]any{
			"action": "watchdog",
			"reason": reason,
			"step":   step,
		},
	})
}

// markPending records the TERM sighting for jobID.
func (s *Scheduler) markPending(jobID int64, p wdPending) {
	s.wdMu.Lock()
	defer s.wdMu.Unlock()
	s.wdPending[jobID] = p
}

// takePending clears and returns the pending escalation for jobID.
func (s *Scheduler) takePending(jobID int64) (wdPending, bool) {
	s.wdMu.Lock()
	defer s.wdMu.Unlock()
	p, ok := s.wdPending[jobID]
	if ok {
		delete(s.wdPending, jobID)
	}
	return p, ok
}

// pendingFor reports the pending escalation for jobID without clearing it.
func (s *Scheduler) pendingFor(jobID int64) (wdPending, bool) {
	s.wdMu.Lock()
	defer s.wdMu.Unlock()
	p, ok := s.wdPending[jobID]
	return p, ok
}

// runWatchdog applies the deadline/stall state machine to one running job
// before its Poll. It returns (wdActive, settled):
//   - wdActive: the job is under watchdog escalation (TERM pending, or
//     breached this very tick), so an observed process death must settle
//     to timed_out, not done/failed.
//   - settled: the grace KILL path already transitioned the job to
//     timed_out; the caller must skip its normal Poll.
func (s *Scheduler) runWatchdog(ctx context.Context, j *store.Job, now int64, refs map[int64]transport.HostRef) (bool, bool) {
	// A user Cancel owns the job's terminal story; never double-act on it.
	if s.isCanceling(j.ID) {
		return false, false
	}
	breach := watchdogBreach(j, now)
	pending, hadPending := s.pendingFor(j.ID)

	switch {
	case hadPending && breach == "":
		// Recovered (e.g. a fresh Beat landed): cancel the escalation.
		s.takePending(j.ID)
		return false, false
	case breach == "":
		return false, false
	case !hadPending:
		// First sighting: graceful TERM, keep running. A failed signal
		// delivery does not abort the escalation — the KILL grace clock
		// runs either way (a dead channel cannot be commanded).
		s.signalJob(ctx, j, refs, "TERM")
		s.markPending(j.ID, wdPending{reason: breach, termAt: now})
		s.wdEvent(now, j.ID, breach, "term")
		return true, false
	case now-pending.termAt > int64(s.opt.GraceTermS):
		// Grace expired: KILL and settle immediately.
		s.signalJob(ctx, j, refs, "KILL")
		s.takePending(j.ID)
		s.wdEvent(now, j.ID, pending.reason, "kill")
		if err := s.settleWatchdog(j, now, pending.reason); err != nil {
			return true, false
		}
		return true, true
	default:
		// TERM still inside the grace window: keep waiting for death.
		return true, false
	}
}

// settleWatchdog transitions running -> timed_out and audits it.
func (s *Scheduler) settleWatchdog(j *store.Job, now int64, reason string) error {
	endedAt := now
	err := s.st.TransitionJob(j.ID, "running", "timed_out", now,
		func(m *store.Job) { m.EndedAt = &endedAt })
	if err != nil {
		return fmt.Errorf("scheduler: timed_out transition job %d: %w", j.ID, err)
	}
	s.wdEvent(now, j.ID, reason, "timed_out")
	return nil
}

// signalJob delivers a signal through the transport; a delivery failure is
// swallowed (the sweep still escalates on the clock, matching the live-SSH
// reality that a dead channel cannot be commanded).
func (s *Scheduler) signalJob(ctx context.Context, j *store.Job, refs map[int64]transport.HostRef, sig string) bool {
	if j.HostID == nil || j.RemotePID == nil {
		return false
	}
	ref, ok := refs[*j.HostID]
	if !ok {
		return false
	}
	return s.tp.Signal(ctx, ref, *j.RemotePID, sig) == nil
}

// leaseExpirySweep expires TTL-breached leases and audits each one. The
// store-side transition already frees the devices (ActiveLeases filters
// state='held', which the admission fleet consumes).
func (s *Scheduler) leaseExpirySweep(now int64) error {
	ids, err := s.st.ExpireLeases(now)
	if err != nil {
		return err
	}
	for _, id := range ids {
		s.logEvent(store.Event{
			Ts:         now,
			Actor:      "scheduler",
			Type:       "store_decision",
			EntityType: "lease",
			EntityID:   id,
			Detail:     map[string]any{"action": "lease_expired", "lease": id},
		})
	}
	return nil
}

// Beat records a progress heartbeat for a job through the store. The api
// layer exposes this later; the scheduler keeps it thin and durable.
func (s *Scheduler) Beat(jobID int64, ts int64) error {
	if err := s.st.Beat(jobID, ts); err != nil {
		return fmt.Errorf("scheduler: Beat(%d): %w", jobID, err)
	}
	return nil
}
