package scheduler_test

// unsatisfiable_test.go covers brief N:
//   - a queue head whose requirements can NEVER statically match any
//     device (unknown tag, VRAM above every card total, impossible
//     runtime) refuses with the stable reason 'unsatisfiable' naming the
//     offending dimension, registers NO backfill blocker, and later jobs
//     flow around it in the same tick (the fence precedent);
//   - a satisfiable-but-busy head still blocks via the backfill guard
//     (regression guard);
//   - a host_pin to a DOWN host is not static-unsatisfiable (the host can
//     return) and keeps its current no_fit behavior;
//   - refusal store_decision events fire only on a reason CHANGE, not
//     once per poll tick (incident: 14,145 events in 12.5h).

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// submitReq is submit-with-full-requirements: the jobSpec fixture helper
// predates tags/runtime/host_pin, so these tests create jobs directly,
// exactly like submitStale/submitRuntime in the sibling suites.
func submitReq(t *testing.T, f *fixture, req store.Requirements, estS *int64) int64 {
	t.Helper()
	f.seq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: fmt.Sprintf("unsat-%d", f.seq),
		Queue:          "gpu",
		Req:            req,
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		EstDurationS:   estS,
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob(%+v): %v", req, err)
	}
	return id
}

// refusalDecisions returns the reason strings of the job's store_decision
// refusal events (every decision event except the 'admitted' ones), in
// insertion order.
func refusalDecisions(t *testing.T, f *fixture, id int64) []string {
	t.Helper()
	events, err := f.st.EventsFor("job", id)
	if err != nil {
		t.Fatalf("EventsFor(job,%d): %v", id, err)
	}
	var out []string
	for _, e := range events {
		if e.Type != "store_decision" || e.Detail == nil {
			continue
		}
		if r, _ := e.Detail["reason"].(string); r != "" && r != "admitted" {
			out = append(out, r)
		}
	}
	return out
}

// ---------------------------------------------------------------- starved-queue head

func TestUnsatisfiableHeadDoesNotStarveQueue(t *testing.T) {
	f := newFixture(t)

	// Head: tags=["nonexistent"]. Host h1 carries [rack1]; the probe
	// writes no device tags — no device in this fleet can EVER match, so
	// it must not become a backfill blocker. Its 1h estimate would, under
	// the old walk, refuse the 10h tail via the backfill guard.
	head := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 10000, Tags: []string{"nonexistent"},
	}, iptr(3600))

	// Tail: legitimate 1-GPU job, 10h est — strictly LONGER than the
	// head's estimate, so the only way it gets in is the head registering
	// no blocker.
	tail := submitReq(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000}, iptr(36000))

	admitted := f.admit(t, baseNow)
	if admitted[head] {
		t.Fatal("unsatisfiable head admitted")
	}
	if !admitted[tail] {
		w, _ := f.sched.WhyNotScheduled(tail)
		d, _ := f.sched.WhyDetail(tail)
		t.Fatalf("tail job %d not admitted (why %q / %s): an impossible head must not starve later jobs",
			tail, w, d)
	}

	f.requireState(t, head, "queued")
	if got := f.why(t, head); got != "unsatisfiable" {
		t.Fatalf("head why = %q, want unsatisfiable", got)
	}
	detail, _ := f.sched.WhyDetail(head)
	if !strings.Contains(detail, "no device in the fleet can ever match (static filter)") {
		t.Fatalf("head detail = %q, want static-filter framing", detail)
	}
	if !strings.Contains(detail, `tags="nonexistent" unmatched`) {
		t.Fatalf("head detail = %q, want the offending tag dimension named", detail)
	}
	// The detail is store-derived: the known host tag shows up.
	if !strings.Contains(detail, "rack1") {
		t.Fatalf("head detail = %q, want known labels from the store", detail)
	}
}

func TestUnsatisfiableVramAboveEveryCard(t *testing.T) {
	// Largest card in the standard fleet: V100 32768MB total.
	f := newFixture(t)
	id := submitReq(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 40000}, nil)
	if f.admit(t, baseNow)[id] {
		t.Fatal("40000MB-each job admitted on a 32768MB-max fleet")
	}
	if got := f.why(t, id); got != "unsatisfiable" {
		t.Fatalf("why = %q, want unsatisfiable", got)
	}
	detail, _ := f.sched.WhyDetail(id)
	if !strings.Contains(detail, "vram_each_mb=40000") || !strings.Contains(detail, "32768") {
		t.Fatalf("detail = %q, want the vram dimension + largest card total", detail)
	}
}

func TestUnsatisfiableUnknownRuntime(t *testing.T) {
	// "metal" is not a runtime any probe can ever report (cuda|rocm|none).
	f := newFixture(t)
	id := submitReq(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Runtime: "metal"}, nil)
	if f.admit(t, baseNow)[id] {
		t.Fatal("runtime=metal job admitted")
	}
	if got := f.why(t, id); got != "unsatisfiable" {
		t.Fatalf("why = %q, want unsatisfiable", got)
	}
	detail, _ := f.sched.WhyDetail(id)
	if !strings.Contains(detail, `runtime="metal"`) {
		t.Fatalf("detail = %q, want the runtime dimension named", detail)
	}
}

// ---------------------------------------------------------------- regression guards

func TestSatisfiableBusyHeadStillBlocksBackfill(t *testing.T) {
	// Regression guard for the backfill guard itself: a head that COULD
	// run (fits the busy V100) but is blocked by occupancy still registers
	// a blocker, so a longer tail must not flow past it.
	f := newFixture(t)
	blocker := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(4 * 3600)})
	f.runToRunning(t, blocker, baseNow)

	// Head of queue after the running job: needs the busy V100 only.
	head := submitReq(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 29000}, iptr(1*3600))
	// Tail fits the free RTX 3060 but its est exceeds the head's
	// remaining time: the backfill guard must keep refusing it.
	tail := submitReq(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000}, iptr(5*3600))

	admitted := f.admit(t, baseNow)
	if admitted[head] {
		t.Fatal("head admitted onto the busy V100")
	}
	if admitted[tail] {
		t.Fatal("long tail backfilled past a SATISFIABLE busy head — backfill guard must still bite")
	}
	// The head is satisfiable (it only awaits capacity): it must NOT be
	// classified unsatisfiable.
	if got := f.why(t, head); got == "unsatisfiable" {
		t.Fatalf("busy but satisfiable head misclassified unsatisfiable")
	}
	if got := f.why(t, tail); got != "no_fit" {
		t.Fatalf("tail why = %q, want no_fit (backfill guard)", got)
	}
}

func TestHostPinDownHostIsNotUnsatisfiable(t *testing.T) {
	// h2 exists in the registry with a gpu row but is currently
	// unreachable: the host can return, so this is the transient no_fit
	// (issue #94 behavior), never the permanent unsatisfiable.
	f := newFixture(t)
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
	}
	f.tp.SetProbe("h2", inv, nil)
	if err := f.sched.RegisterHost(store.Host{
		Name: "h2", SSHTarget: "agent@h2", SSHPort: 22,
		ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("RegisterHost(h2): %v", err)
	}
	if err := f.st.SetHostState("h2", "unreachable", baseNow); err != nil {
		t.Fatalf("SetHostState(h2, unreachable): %v", err)
	}

	id := submitReq(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, HostPin: "h2"}, nil)
	if f.admit(t, baseNow)[id] {
		t.Fatal("pinned job admitted onto a down host")
	}
	if got := f.why(t, id); got != "no_fit" {
		t.Fatalf("why = %q, want no_fit (down host is transient, not static-unsatisfiable)", got)
	}
}

// ---------------------------------------------------------------- refusal event dedup

func TestRefusalEventRecordedOnChangeOnly(t *testing.T) {
	// Three ticks with the same refusal write ONE store_decision event
	// (pre-fix: one per tick — 14,145 rows in the incident).
	f := newFixture(t)
	id := submitReq(t, f, store.Requirements{GPUs: 2, VRAMEachMB: 29000}, nil) // only gpu0 fits statically; 2 free cards never exist -> no_fit forever
	for i := 0; i < 3; i++ {
		if f.admit(t, baseNow)[id] {
			t.Fatal("2-gpu job unexpectedly admitted")
		}
	}
	if got := refusalDecisions(t, f, id); len(got) != 1 || got[0] != "no_fit" {
		t.Fatalf("refusal decisions after 3 identical ticks = %v, want exactly [no_fit]", got)
	}
}

func TestRefusalEventWrittenAgainOnReasonChange(t *testing.T) {
	// not_before ticks write one event; once the window opens the reason
	// changes to no_fit and a SECOND event lands — dedup keys on the
	// reason string changing, not on a one-shot suppression.
	f := newFixture(t)
	f.seq++
	gated, err := f.st.CreateJob(store.Job{
		IdempotencyKey: fmt.Sprintf("gated-%d", f.seq),
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 2, VRAMEachMB: 29000},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		NotBefore:      iptr(baseNow + 1000),
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob(gated): %v", err)
	}

	f.admit(t, baseNow)
	f.admit(t, baseNow)
	if got := refusalDecisions(t, f, gated); len(got) != 1 || got[0] != "not_before" {
		t.Fatalf("refusal decisions before the window opens = %v, want exactly [not_before]", got)
	}

	f.admit(t, laterNow) // window open: reason becomes no_fit
	if got := refusalDecisions(t, f, gated); len(got) != 2 || got[1] != "no_fit" {
		t.Fatalf("refusal decisions after the reason changed = %v, want [not_before no_fit]", got)
	}

	// Same reason again: still two events.
	f.admit(t, laterNow)
	if got := refusalDecisions(t, f, gated); len(got) != 2 {
		t.Fatalf("refusal decisions after repeat tick = %v, want 2 (change-only writes)", got)
	}
}

func TestUnsatisfiableRefusalRecordedOnceAcrossTicks(t *testing.T) {
	// The new reason dedups like every other refusal.
	f := newFixture(t)
	head := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 10000, Tags: []string{"cuda"},
	}, nil)
	for i := 0; i < 5; i++ {
		f.admit(t, baseNow)
	}
	if got := refusalDecisions(t, f, head); len(got) != 1 || got[0] != "unsatisfiable" {
		t.Fatalf("refusal decisions after 5 ticks = %v, want exactly [unsatisfiable]", got)
	}
}

// Scheduler restart semantics (memory-only map): a fresh Scheduler re-
// records one event per still-blocked job — explicitly allowed by brief N.
// This pins that the dedup state is in-memory only and does not leak
// through the store.
func TestRefusalDedupRestartRecordsOnce(t *testing.T) {
	f := newFixture(t)
	// 2x29000MB: only gpu0 clears the static filter, so no_fit (not
	// unsatisfiable) holds it in the queue across all ticks.
	id := submitReq(t, f, store.Requirements{GPUs: 2, VRAMEachMB: 29000}, nil)
	f.admit(t, baseNow)
	if got := refusalDecisions(t, f, id); len(got) != 1 {
		t.Fatalf("refusal decisions = %v, want 1", got)
	}

	// "Restart": new Scheduler over the same store, one more tick.
	restarted := scheduler.New(f.st, f.tp, scheduler.Options{
		ProbeIntervalS: 60, PollIntervalS: 1, GraceTermS: 1, Backfill: true,
	})
	if _, err := restarted.AdmitOnce(context.Background(), baseNow+60); err != nil {
		t.Fatalf("AdmitOnce after restart: %v", err)
	}
	if got := refusalDecisions(t, f, id); len(got) != 2 {
		t.Fatalf("refusal decisions after restart tick = %v, want 2 (one re-record per job is allowed)", got)
	}
	_, err := restarted.WhyNotScheduled(id)
	if err != nil {
		t.Fatalf("WhyNotScheduled after restart: %v", err)
	}
}
