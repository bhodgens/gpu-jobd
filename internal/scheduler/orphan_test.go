package scheduler_test

// orphan_test.go covers opt-in post-exit process-group cleanup (brief I):
// a job whose may_preempt_tags include "cleanup-orphans" gets a TERM to
// its (setsid) process group after the exited->done/failed transition,
// escalated to KILL GraceTermS ticks later on a subsequent PollOnce.
// Jobs without the tag, jobs settled via user cancel, and transports
// without the optional GroupKiller capability must not group-kill.
// Determinism: fixed clock ticks, GraceTermS=1 via the standard fixture.

import (
	"context"
	"testing"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// groupCleanupEvent finds the newest store_decision event on job id whose
// detail.action is "group_cleanup" with the given step; nil when absent.
func groupCleanupEvent(t *testing.T, f *fixture, jobID int64, step string) map[string]any {
	t.Helper()
	events, err := f.st.EventsFor("job", jobID)
	if err != nil {
		t.Fatalf("EventsFor(job,%d) error = %v", jobID, err)
	}
	var found map[string]any
	for _, e := range events {
		if e.Type != "store_decision" || e.Detail == nil {
			continue
		}
		if e.Detail["action"] == "group_cleanup" && e.Detail["step"] == step {
			found = e.Detail
		}
	}
	return found
}

func requireNoGroupKill(t *testing.T, f *fixture, step string) {
	t.Helper()
	for _, sig := range f.tp.KillGroups() {
		if sig == step {
			t.Fatalf("unexpected KillGroup %s recorded, want none", step)
		}
	}
}

func TestOrphanCleanupOptIn(t *testing.T) {
	t.Run("tagged job: TERM after exit, KILL after grace", func(t *testing.T) {
		f := newFixture(t)
		id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000, mayPreempt: []string{"cleanup-orphans"}})
		pid := f.runToRunning(t, id, baseNow)

		f.tp.Finish(pid, 0)
		f.poll(t, baseNow+1)
		f.requireState(t, id, "done")

		// TERM fired exactly once, against the wrapper pid as pgid.
		if got := f.tp.KillGroups(); len(got) != 1 || got[0] != "TERM" {
			t.Fatalf("KillGroups() after exit = %v, want [TERM]", got)
		}
		calls := f.tp.KillGroupCalls()
		if calls[0]["pgid"] != pid || calls[0]["host"] != "h1" {
			t.Fatalf("KillGroup call = %v, want pgid %d on h1", calls[0], pid)
		}
		d := groupCleanupEvent(t, f, id, "term")
		if d == nil {
			t.Fatal("no store_decision group_cleanup step=term event after exit")
		}
		// Detail rides the JSON event column: ints round-trip as float64.
		if pgid, _ := d["pgid"].(float64); int(pgid) != pid {
			t.Fatalf("group_cleanup term event pgid = %v, want %d", d["pgid"], pid)
		}

		// Inside the grace window (GraceTermS=1): still only TERM.
		f.poll(t, baseNow+2)
		requireNoGroupKill(t, f, "KILL")

		// Past the grace window: the escalation tick sends KILL.
		f.poll(t, baseNow+3)
		if got := f.tp.KillGroups(); len(got) != 2 || got[1] != "KILL" {
			t.Fatalf("KillGroups() after grace = %v, want [TERM KILL]", got)
		}
		if d := groupCleanupEvent(t, f, id, "kill"); d == nil {
			t.Fatalf("group_cleanup kill event = %v, want one", d)
		} else if pgid, _ := d["pgid"].(float64); int(pgid) != pid {
			t.Fatalf("group_cleanup kill event pgid = %v, want %d", d["pgid"], pid)
		}

		// Escalation is one-shot: further ticks record nothing more.
		f.poll(t, baseNow+4)
		f.poll(t, baseNow+10)
		if got := f.tp.KillGroups(); len(got) != 2 {
			t.Fatalf("KillGroups() after escalation settled = %v, want exactly [TERM KILL]", got)
		}
	})

	t.Run("nonzero exit (failed) still cleans up", func(t *testing.T) {
		f := newFixture(t)
		id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000, mayPreempt: []string{"cleanup-orphans"}})
		pid := f.runToRunning(t, id, baseNow)

		f.tp.Finish(pid, 3)
		f.poll(t, baseNow+1)
		f.requireState(t, id, "failed")
		if got := f.tp.KillGroups(); len(got) != 1 || got[0] != "TERM" {
			t.Fatalf("KillGroups() after failed exit = %v, want [TERM]", got)
		}
	})

	t.Run("untagged job: no group kills", func(t *testing.T) {
		f := newFixture(t)
		id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})
		pid := f.runToRunning(t, id, baseNow)

		f.tp.Finish(pid, 0)
		f.poll(t, baseNow+1)
		f.requireState(t, id, "done")
		f.poll(t, baseNow+3) // past any grace window
		if got := f.tp.KillGroups(); len(got) != 0 {
			t.Fatalf("KillGroups() for untagged job = %v, want none", got)
		}
		if d := groupCleanupEvent(t, f, id, "term"); d != nil {
			t.Fatalf("unexpected group_cleanup event on untagged job: %v", d)
		}
	})

	t.Run("unrelated preempt tag does not opt in", func(t *testing.T) {
		f := newFixture(t)
		id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000, mayPreempt: []string{"rack1"}})
		pid := f.runToRunning(t, id, baseNow)

		f.tp.Finish(pid, 0)
		f.poll(t, baseNow+1)
		f.requireState(t, id, "done")
		f.poll(t, baseNow+3)
		if got := f.tp.KillGroups(); len(got) != 0 {
			t.Fatalf("KillGroups() for tag rack1 = %v, want none (only cleanup-orphans opts in)", got)
		}
	})
}

// noGroupKiller hides the optional GroupKiller capability from a real
// transport: the embedded interface promotes only the five Transport
// methods, so the scheduler's type assertion must fail and cleanup must
// be skipped silently.
type noGroupKiller struct {
	transport.Transport
}

func TestOrphanCleanupWithoutGroupKiller(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:) error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	inner := transport.NewFake()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda", VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
		CPUCores:   8,
		MemTotalMB: 32 * 1024,
	}
	inner.SetProbe("h1", inv, nil)
	tp := noGroupKiller{Transport: inner}
	sched := scheduler.New(st, tp, scheduler.Options{
		ProbeIntervalS: 60,
		PollIntervalS:  1,
		GraceTermS:     1,
		Backfill:       true,
	})
	if err := sched.RegisterHost(store.Host{
		Name:           "h1",
		SSHTarget:      "agent@h1",
		SSHPort:        22,
		ProbeIntervalS: 60,
		State:          "up",
	}); err != nil {
		t.Fatalf("RegisterHost error = %v", err)
	}

	ctx := context.Background()
	id, err := st.CreateJob(store.Job{
		IdempotencyKey: "orphan-nogk",
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 10000},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		MayPreemptTags: []string{"cleanup-orphans"},
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	if _, err := sched.AdmitOnce(ctx, baseNow); err != nil {
		t.Fatalf("AdmitOnce error = %v", err)
	}
	if err := sched.PollOnce(ctx, baseNow); err != nil {
		t.Fatalf("PollOnce(launch) error = %v", err)
	}
	j, err := st.GetJob(id)
	if err != nil || j.State != "running" || j.RemotePID == nil {
		t.Fatalf("job after launch = %+v (err %v), want running with pid", j, err)
	}
	inner.Finish(*j.RemotePID, 0)

	// Transition ticks plus escalation ticks past GraceTermS: the job
	// settles to done and the scheduler never panics on the missing
	// capability (cleanup is silently skipped).
	for _, now := range []int64{baseNow + 1, baseNow + 2, baseNow + 5} {
		if err := sched.PollOnce(ctx, now); err != nil {
			t.Fatalf("PollOnce(now=%d) error = %v", now, err)
		}
	}
	j, err = st.GetJob(id)
	if err != nil || j.State != "done" {
		t.Fatalf("job final state = %+v (err %v), want done", j, err)
	}
	if got := inner.KillGroups(); len(got) != 0 {
		t.Fatalf("KillGroups() with non-GroupKiller transport = %v, want none", got)
	}
}
