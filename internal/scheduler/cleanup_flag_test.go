package scheduler_test

// cleanup_flag_test.go covers brief K: cleanup_orphans promoted from the
// may_preempt_tags "cleanup-orphans" convention to a first-class job
// option (migration 006). Pins:
//   - a job with CleanupOrphans=true gets the full TERM -> (grace) -> KILL
//     process-group flow on the exited path (same machinery as the legacy
//     tag tests in orphan_test.go);
//   - a legacy job carrying ONLY the magic tag still cleans up (back-compat);
//   - a job with neither opt still does not (default is no cleanup).
// Determinism: fixed clock ticks, GraceTermS=1 via the standard fixture.

import (
	"fmt"
	"testing"

	"gpu-jobd/internal/store"
)

// submitCleanupJob creates a queued job through the fixture store with the
// given first-class flag and legacy tags, bypassing the committed
// jobSpec helper (which predates migration 006 and must not be modified).
func submitCleanupJob(t *testing.T, f *fixture, key string, cleanupOrphans bool, tags []string) int64 {
	t.Helper()
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: fmt.Sprintf("cleanup-%s", key),
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 10000},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		MayPreemptTags: tags,
		CleanupOrphans: cleanupOrphans,
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob(%s) error = %v", key, err)
	}
	return id
}

func TestOrphanCleanupFlag(t *testing.T) {
	t.Run("CleanupOrphans flag: TERM after exit, KILL after grace", func(t *testing.T) {
		f := newFixtureOneGPU(t)
		id := submitCleanupJob(t, f, "flag-on", true, nil)
		pid := f.runToRunning(t, id, baseNow)

		f.tp.Finish(pid, 0)
		f.poll(t, baseNow+1)
		f.requireState(t, id, "done")

		if got := f.tp.KillGroups(); len(got) != 1 || got[0] != "TERM" {
			t.Fatalf("KillGroups() after exit = %v, want [TERM]", got)
		}
		if d := groupCleanupEvent(t, f, id, "term"); d == nil {
			t.Fatal("no store_decision group_cleanup step=term event after flag-driven exit")
		}
		// Inside the grace window: still only TERM.
		f.poll(t, baseNow+2)
		requireNoGroupKill(t, f, "KILL")
		// Past the grace window: KILL escalation fires exactly once.
		f.poll(t, baseNow+3)
		if got := f.tp.KillGroups(); len(got) != 2 || got[1] != "KILL" {
			t.Fatalf("KillGroups() after grace = %v, want [TERM KILL]", got)
		}
		if d := groupCleanupEvent(t, f, id, "kill"); d == nil {
			t.Fatal("no group_cleanup step=kill event after grace")
		}
	})

	t.Run("legacy tag alone still cleans (back-compat)", func(t *testing.T) {
		f := newFixtureOneGPU(t)
		id := submitCleanupJob(t, f, "legacy-tag", false, []string{"cleanup-orphans"})
		pid := f.runToRunning(t, id, baseNow)

		f.tp.Finish(pid, 0)
		f.poll(t, baseNow+1)
		f.requireState(t, id, "done")
		if got := f.tp.KillGroups(); len(got) != 1 || got[0] != "TERM" {
			t.Fatalf("KillGroups() for legacy-tag job = %v, want [TERM] (convention still honored)", got)
		}
	})

	t.Run("both off: no group kills", func(t *testing.T) {
		f := newFixtureOneGPU(t)
		id := submitCleanupJob(t, f, "both-off", false, []string{"rack1"})
		pid := f.runToRunning(t, id, baseNow)

		f.tp.Finish(pid, 0)
		f.poll(t, baseNow+1)
		f.requireState(t, id, "done")
		f.poll(t, baseNow+3) // past any grace window
		if got := f.tp.KillGroups(); len(got) != 0 {
			t.Fatalf("KillGroups() for opted-out job = %v, want none", got)
		}
		if d := groupCleanupEvent(t, f, id, "term"); d != nil {
			t.Fatalf("unexpected group_cleanup event on opted-out job: %v", d)
		}
	})
}
