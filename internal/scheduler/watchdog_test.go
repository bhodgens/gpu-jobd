package scheduler_test

// Watchdog contract tests (leaf 02b, brief A §3): deadline TERM-then-KILL
// flow, stall flow with beat recovery, and lease-TTL expiry freeing devices
// for admission. Determinism: fixed clock ticks, no time.Now, no sleeps.
//
// Signal assertions ride the store_decision event stream (Fake has no
// signal accessor): the watchdog records
// {action:"watchdog", reason:"deadline"|"stalled", step:"term"|"kill"|"timed_out"}
// events on the job; lease expiry records
// {action:"lease_expired"} events on the lease.

import (
	"fmt"
	"testing"

	"gpu-jobd/internal/store"
)

// wdSpec extends the scheduler_test fixture's submit shape with the
// watchdog columns (jobSpec is a committed gate file's type; jobs with
// watchdog fields are created directly here).
type wdSpec struct {
	gpus        int
	vramEachMB  int64
	deadlineS   *int64
	stallAfterS *int64
}

var wdSeq int

func submitWatchdog(t *testing.T, f *fixture, s wdSpec) int64 {
	t.Helper()
	wdSeq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: fmt.Sprintf("wd-%d", wdSeq),
		Queue:          "gpu",
		Req: store.Requirements{
			GPUs:       s.gpus,
			VRAMEachMB: s.vramEachMB,
		},
		Command:     []string{"sleep", "60"},
		Submitter:   "test",
		Priority:    "normal",
		DeadlineS:   s.deadlineS,
		StallAfterS: s.stallAfterS,
		State:       "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob(watchdog) error = %v", err)
	}
	return id
}

// watchdogEvent finds the newest store_decision event on job id whose
// detail.action is "watchdog" and returns its detail (nil when absent).
func watchdogEvent(t *testing.T, f *fixture, jobID int64, step string) map[string]any {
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
		if e.Detail["action"] == "watchdog" && e.Detail["step"] == step {
			found = e.Detail
		}
	}
	return found
}

// requireNoWatchdogEvent fails if any watchdog event with the given step exists.
func requireNoWatchdogEvent(t *testing.T, f *fixture, jobID int64, step string) {
	t.Helper()
	if d := watchdogEvent(t, f, jobID, step); d != nil {
		t.Fatalf("unexpected watchdog event step=%q on job %d: %v", step, jobID, d)
	}
}

// ---------------------------------------------------------------- deadline

func TestWatchdogDeadline(t *testing.T) {
	t.Run("term then observed-dead settles timed_out", func(t *testing.T) {
		f := newFixture(t)
		id := submitWatchdog(t, f, wdSpec{gpus: 1, vramEachMB: 10000, deadlineS: iptr(10)})
		pid := f.runToRunning(t, id, baseNow)

		// Signals are recorded, not executed: the process survives the TERM
		// so the intermediate running state is observable.
		f.tp.FailSignals("h1")

		// now - started_at = 11 > deadline 10 -> first sighting: TERM only.
		f.poll(t, baseNow+11)
		f.requireState(t, id, "running")
		d := watchdogEvent(t, f, id, "term")
		if d == nil {
			t.Fatal("no watchdog step=term event after deadline breach")
		}
		if d["reason"] != "deadline" {
			t.Fatalf("deadline term event reason = %v, want \"deadline\"", d["reason"])
		}
		requireNoWatchdogEvent(t, f, id, "kill")
		requireNoWatchdogEvent(t, f, id, "timed_out")
		f.requireState(t, id, "running")

		// Process observed dead -> timed_out.
		f.tp.Finish(pid, 143)
		f.poll(t, baseNow+12)
		f.requireState(t, id, "timed_out")
		if d := watchdogEvent(t, f, id, "timed_out"); d == nil || d["reason"] != "deadline" {
			t.Fatalf("watchdog timed_out event = %v, want reason deadline", d)
		}
	})

	t.Run("grace expiry escalates to kill and settles immediately", func(t *testing.T) {
		f := newFixture(t)
		id := submitWatchdog(t, f, wdSpec{gpus: 1, vramEachMB: 10000, deadlineS: iptr(10)})
		f.runToRunning(t, id, baseNow)
		f.tp.FailSignals("h1") // the process ignores TERM

		f.poll(t, baseNow+11) // first sighting -> TERM
		f.requireState(t, id, "running")

		// GraceTermS is 1 in the fixture; now-termAt = 2 > 1 -> KILL + timed_out.
		f.poll(t, baseNow+13)
		if d := watchdogEvent(t, f, id, "kill"); d == nil || d["reason"] != "deadline" {
			t.Fatalf("watchdog kill event = %v, want reason deadline", d)
		}
		f.requireState(t, id, "timed_out")
	})
}

// ---------------------------------------------------------------- stall

func TestWatchdogStall(t *testing.T) {
	t.Run("stale beat keeps the job running; a fresh beat recovers it", func(t *testing.T) {
		f := newFixture(t)
		id := submitWatchdog(t, f, wdSpec{gpus: 1, vramEachMB: 10000, stallAfterS: iptr(60)})
		f.runToRunning(t, id, baseNow)
		f.tp.FailSignals("h1")

		// 100s without any beat, stall_after 60 -> stall TERM.
		f.poll(t, baseNow+100)
		f.requireState(t, id, "running")
		d := watchdogEvent(t, f, id, "term")
		if d == nil {
			t.Fatal("no watchdog step=term event after stall breach")
		}
		if d["reason"] != "stalled" {
			t.Fatalf("stall term event reason = %v, want \"stalled\"", d["reason"])
		}

		// Beat lands; next poll sees fresh activity -> pending kill is
		// cancelled, not escalated.
		if err := f.sched.Beat(id, baseNow+140); err != nil {
			t.Fatalf("Beat(%d) error = %v", id, err)
		}
		f.poll(t, baseNow+150)
		f.requireState(t, id, "running")
		requireNoWatchdogEvent(t, f, id, "kill")
		requireNoWatchdogEvent(t, f, id, "timed_out")
	})

	t.Run("unresponsive stall escalates to kill after grace", func(t *testing.T) {
		f := newFixture(t)
		id := submitWatchdog(t, f, wdSpec{gpus: 1, vramEachMB: 10000, stallAfterS: iptr(60)})
		f.runToRunning(t, id, baseNow)
		f.tp.FailSignals("h1")

		f.poll(t, baseNow+100) // TERM (stalled)
		f.poll(t, baseNow+102) // grace 1s elapsed -> KILL + timed_out
		if d := watchdogEvent(t, f, id, "kill"); d == nil || d["reason"] != "stalled" {
			t.Fatalf("watchdog kill event = %v, want reason stalled", d)
		}
		f.requireState(t, id, "timed_out")
	})
}

// ---------------------------------------------------------------- lease TTL

func TestWatchdogLeaseTTL(t *testing.T) {
	f := newFixtureOneGPU(t)

	leaseID, err := f.st.CreateLease(store.Lease{
		Holder:     "dead-agent",
		DeviceIDs:  []string{gpu0ID},
		AcquiredAt: baseNow,
		ExpiresAt:  iptr(baseNow + 5),
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease error = %v", err)
	}

	// Blocked while the lease is held.
	id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})
	if admitted := f.admit(t, baseNow); admitted[id] {
		t.Fatalf("job %d admitted while lease %d is held", id, leaseID)
	}

	// Sweep inside PollOnce expires the lease once now passes expires_at.
	f.poll(t, baseNow+10)

	leases, err := f.st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases error = %v", err)
	}
	for _, l := range leases {
		if l.ID == leaseID {
			t.Fatalf("lease %d still active after expiry sweep", leaseID)
		}
	}
	events, err := f.st.EventsFor("lease", leaseID)
	if err != nil {
		t.Fatalf("EventsFor(lease,%d) error = %v", leaseID, err)
	}
	sawExpiry := false
	for _, e := range events {
		if e.Type == "store_decision" && e.Detail["action"] == "lease_expired" {
			sawExpiry = true
		}
	}
	if !sawExpiry {
		t.Fatalf("no lease_expired store_decision on lease %d (events: %+v)", leaseID, events)
	}

	// Freed device becomes admissible.
	if admitted := f.admit(t, baseNow+10); !admitted[id] {
		t.Fatalf("job %d not admitted after lease %d expired (device should be free)", id, leaseID)
	}
	f.requireState(t, id, "admitted", "running")
}
