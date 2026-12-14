package scheduler

// orphan.go implements opt-in post-exit process-group cleanup (brief I).
//
// PROBLEM: SSH.Launch wraps the command in `setsid nohup bash -c '<cmd>;
// echo exit=$? > <done>'`, so the wrapper is a process-group leader. When
// the wrapper exits, grandchildren that daemonized mid-script (llama-server,
// orphaned workers) keep holding GPU VRAM; the next probe marks the card
// foreign_work and the lane blocks ITSELF with its own orphan.
//
// DESIGN (owned-orphans + opt-in, never default-kill — default cleanup
// would break intentional daemonize patterns):
//   - A job opts in via the first-class store.Job.CleanupOrphans column
//     (migration 006, API/CLI/MCP `cleanup_orphans`). The legacy tag
//     convention (MayPreemptTags contains "cleanup-orphans") is still
//     honored so rows written before the column keep their behavior. The
//     tag string is not a lease tag, so it never matches a held lease's
//     tags and does not alter preemption.
//   - The cleanup seam is the OPTIONAL transport.GroupKiller interface,
//     discovered by type assertion. Transports that do not implement it
//     (a future resident-worker backend that owns its own process tree, or
//     any custom test double) silently skip cleanup — job transitions are
//     unaffected.
//   - On the 'exited' path, AFTER the running->done/failed transition
//     commits: KillGroup(TERM) best-effort, then after GraceTermS the next
//     PollOnce tick escalates to KillGroup(KILL). Pending escalations ride
//     an in-memory map (like canceling); they do NOT survive a broker
//     restart — a restarted broker loses only the KILL escalation of a
//     group it already TERM'd, an accepted v1 trade-off.
//   - The 'gone' path (wrapper died WITHOUT the done marker, e.g. the
//     broker was down and the shell never recorded an exit) gets NO
//     cleanup: the group state is unknown. The wrapper may have died
//     mid-spawn with children still legitimately starting, and killing on
//     ambiguous evidence risks sweeping processes the broker never proved
//     it owned. Orphan evidence requires the marker.
//   - A user-cancel settled job ('canceled') is also skipped: the Cancel
//     flow already signals the whole tree through transport.Signal.
//   - Cleanup errors NEVER fail the job transition: the state change is
//     already durable; a failed sweep is logged to stderr (the group may
//     already be dead) and the escalation clock keeps running, matching
//     the watchdog's "a dead channel cannot be commanded" rule.

import (
	"context"
	"fmt"
	"os"

	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// orphanCleanupTag is the legacy MayPreemptTags value a job carried to opt
// in to post-exit process-group cleanup. Migration 006 promoted this to the
// first-class store.Job.CleanupOrphans column; the tag is still honored so
// jobs submitted before the column existed keep their cleanup behavior.
const orphanCleanupTag = "cleanup-orphans"

// wantsOrphanCleanup reports whether j opted in to post-exit process-group
// cleanup: via the first-class CleanupOrphans column (migration 006) or,
// for legacy jobs, via the may_preempt_tags convention.
func wantsOrphanCleanup(j *store.Job) bool {
	if j.CleanupOrphans {
		return true
	}
	// Legacy deprecation: pre-006 jobs opted in by stuffing the magic
	// string into may_preempt_tags. Kept so old rows keep working; new
	// submitters should use the cleanup_orphans field instead.
	for _, t := range j.MayPreemptTags {
		if t == orphanCleanupTag {
			return true
		}
	}
	return false
}

// groupCleanupPending is an in-flight escalation: the wrapper exited, the
// job transition committed, and TERM has been sent to its process group;
// the KILL follow-up fires once GraceTermS has elapsed.
type groupCleanupPending struct {
	ref    transport.HostRef
	pgid   int
	termAt int64
}

// groupKillEvent emits the store_decision audit event for one cleanup step.
func (s *Scheduler) groupKillEvent(now, jobID int64, step string, pgid int) {
	s.logEvent(store.Event{
		Ts:         now,
		Actor:      "scheduler",
		Type:       "store_decision",
		EntityType: "job",
		EntityID:   jobID,
		Detail: map[string]any{
			"action": "group_cleanup",
			"step":   step,
			"pgid":   pgid,
		},
	})
}

// markGroupKillPending records the TERM sighting for jobID.
func (s *Scheduler) markGroupKillPending(jobID int64, p groupCleanupPending) {
	s.groupMu.Lock()
	defer s.groupMu.Unlock()
	s.groupKills[jobID] = p
}

// takeExpiredGroupKills removes and returns the escalations whose TERM is
// older than GraceTermS ticks at now.
func (s *Scheduler) takeExpiredGroupKills(now int64) map[int64]groupCleanupPending {
	s.groupMu.Lock()
	defer s.groupMu.Unlock()
	var expired map[int64]groupCleanupPending
	for id, p := range s.groupKills {
		if now-p.termAt > int64(s.opt.GraceTermS) {
			if expired == nil {
				expired = make(map[int64]groupCleanupPending)
			}
			expired[id] = p
			delete(s.groupKills, id)
		}
	}
	return expired
}

// startGroupCleanup fires the TERM step for a just-finished opted-in job.
// Called strictly after the running->done/failed transition commits.
// A transport without the optional GroupKiller capability skips silently.
func (s *Scheduler) startGroupCleanup(ctx context.Context, now int64, j *store.Job, ref transport.HostRef) {
	if !wantsOrphanCleanup(j) || j.RemotePID == nil {
		return
	}
	gk, ok := s.tp.(transport.GroupKiller)
	if !ok {
		// Transport cannot address process groups: nothing to sweep and
		// no error to report — cleanup is an optional capability.
		return
	}
	pgid := *j.RemotePID // setsid wrapper: pid == pgid
	if err := gk.KillGroup(ctx, ref, pgid, "TERM"); err != nil {
		// Best-effort: the transition is already durable. Keep the KILL
		// escalation clock running — a dead channel cannot be commanded.
		fmt.Fprintf(os.Stderr, "jobd: group cleanup TERM job %d pgid %d: %v\n", j.ID, pgid, err)
	}
	s.groupKillEvent(now, j.ID, "term", pgid)
	s.markGroupKillPending(j.ID, groupCleanupPending{ref: ref, pgid: pgid, termAt: now})
}

// escalateGroupKills is the per-tick sweep: any cleanup whose TERM is
// older than GraceTermS gets the KILL follow-up and is forgotten.
func (s *Scheduler) escalateGroupKills(ctx context.Context, now int64) {
	expired := s.takeExpiredGroupKills(now)
	if len(expired) == 0 {
		return
	}
	gk, ok := s.tp.(transport.GroupKiller)
	if !ok {
		// Capability cannot vanish mid-process (s.tp is fixed), but stay
		// defensive: drop the pendings rather than leak them.
		return
	}
	for jobID, p := range expired {
		if err := gk.KillGroup(ctx, p.ref, p.pgid, "KILL"); err != nil {
			fmt.Fprintf(os.Stderr, "jobd: group cleanup KILL job %d pgid %d: %v\n", jobID, p.pgid, err)
		}
		s.groupKillEvent(now, jobID, "kill", p.pgid)
	}
}
