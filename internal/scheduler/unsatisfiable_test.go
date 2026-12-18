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

// ---------------------------------------------------------------- idle ceiling (issue #6)

// newIdleProbedFixture is the standard two-card fleet with an
// authoritative CLEAN occupancy verdict per device (ForeignPIDs set to an
// explicit empty slice), which is what makes RegisterHost stamp
// device.last_probe_at — the idle-ceiling arm requires a FRESH probe, and
// the stock fixture leaves the stamp NULL (nil verdict = unknown).
// Admission ticks must therefore run on wall-clock nowUnix(), the same
// convention as the issue94 freshness suite.
func newIdleProbedFixture(t *testing.T) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000),
				ForeignPIDs: []transport.ForeignProcess{}},
			{Key: "gpu1", Model: "RTX 3060", Runtime: "cuda",
				VRAMTotalMB: iptr(12288), VRAMFreeMB: iptr(11000),
				ForeignPIDs: []transport.ForeignProcess{}},
		},
		CPUCores:   16,
		MemTotalMB: 64 * 1024,
	}
	return newFixtureWith(t, inv)
}

func TestUnsatisfiableIdleCeilingHeadFlowsAround(t *testing.T) {
	// Issue #6 incident shape: a demand above the idle card's FREE but
	// below its TOTAL passes the total-based filter (12000 <= 12288) yet
	// can never pass the live-free fit — the 3060 idles at 11000MB free
	// with the driver reservation. Pinned by tag to that card, the head
	// must classify unsatisfiable and the V100 tail must flow around it
	// in the same tick.
	f := newIdleProbedFixture(t)
	head := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 12000, Tags: []string{"model:3060"},
	}, iptr(3600))
	tail := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 29000, Tags: []string{"model:v100"},
	}, iptr(36000))

	admitted := f.admit(t, nowUnix())
	if admitted[head] {
		t.Fatal("idle-short head admitted onto a card with less free than demanded")
	}
	if !admitted[tail] {
		w, _ := f.sched.WhyNotScheduled(tail)
		d, _ := f.sched.WhyDetail(tail)
		t.Fatalf("tail %d not admitted (why %q / %s): an idle-ceiling head must not starve the tier",
			tail, w, d)
	}
	if got := f.why(t, head); got != "unsatisfiable" {
		d, _ := f.sched.WhyDetail(head)
		t.Fatalf("head why = %q, want unsatisfiable (%s)", got, d)
	}
	detail, _ := f.sched.WhyDetail(head)
	if !strings.Contains(detail, "vram_each_mb=12000") ||
		!strings.Contains(detail, "idle") {
		t.Fatalf("head detail = %q, want the idle-ceiling vram framing", detail)
	}
	// Stable framing shared with the other static refusals.
	if !strings.Contains(detail, "no device in the fleet can ever match (static filter)") {
		t.Fatalf("head detail = %q, want static-filter framing", detail)
	}
}

func TestIdleCardWithEnoughFreeStaysSatisfiable(t *testing.T) {
	// Precision guards for the new arm: demand UNDER the idle free
	// (10500 <= 11000) must still admit on the pinned card, and an
	// unpinned 12000MB demand must admit on the idle V100 rather than
	// being swept into the idle-ceiling refusal for the 3060.
	f := newIdleProbedFixture(t)
	ok := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 10500, Tags: []string{"model:3060"},
	}, iptr(3600))
	if !f.admit(t, nowUnix())[ok] {
		d, _ := f.sched.WhyDetail(ok)
		t.Fatalf("10500MB job on an idle 11000MB-free card refused: %s", d)
	}

	f2 := newIdleProbedFixture(t)
	unpinned := submitReq(t, f2, store.Requirements{GPUs: 1, VRAMEachMB: 12000}, nil)
	if !f2.admit(t, nowUnix())[unpinned] {
		w, _ := f2.sched.WhyNotScheduled(unpinned)
		d, _ := f2.sched.WhyDetail(unpinned)
		t.Fatalf("unpinned 12000MB job not admitted (why %q / %s) although the idle V100 has 30000MB free", w, d)
	}
}

func TestUsableCeilingEmptyIdleCardBoundsAsk(t *testing.T) {
	// Issue #7 gate: a 3060 idling at 11000 free (total 12288) caps the
	// fleet ask at 11000 — a 12000 request (the four-wave incident spec)
	// is known-impossible, the V100's 30000 is the emptiest candidate.
	f := newIdleProbedFixture(t)
	ceil, ext, known := f.sched.UsableVRAMCeiling(store.Requirements{GPUs: 1, VRAMEachMB: 12000})
	if !known {
		t.Fatal("ceiling unknown on a fully-probed idle fleet")
	}
	if ceil != 30000 || !strings.Contains(ext, "gpu0") {
		t.Fatalf("ceiling = (%d, %q), want (30000, h1:gpu0)", ceil, ext)
	}
	// Capability-pinned to the short card, the binding ceiling is that
	// card's idle free: 11000 < 12000 would reject.
	ceil, ext, known = f.sched.UsableVRAMCeiling(store.Requirements{
		GPUs: 1, VRAMEachMB: 12000, Model: "3060",
	})
	if !known || ceil != 11000 || !strings.Contains(ext, "gpu1") {
		t.Fatalf("3060-pinned ceiling = (%d, %q, %v), want (11000, h1:gpu1, true)", ceil, ext, known)
	}
}

func TestUsableCeilingDualTenancyCountsReleasableDemand(t *testing.T) {
	// Owner ruling: the ceiling is what the card offers WHEN the job
	// would run — a resident broker job's VRAM counts back. The V100
	// carries a running tenant holding 29000MB: free drops to 1000, but
	// the ceiling stays 30000 (1000 + released 29000), so a 26000 ask is
	// NOT rejected even though the card is busy right now.
	f := newIdleProbedFixture(t)
	tenant := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(3600)})
	f.runToRunning(t, tenant, nowUnix())
	// Simulate the tenant's drawdown on the probe reading of gpu0.
	devs, err := f.st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	for _, d := range devs {
		if strings.HasSuffix(d.ExtID, "gpu0") {
			used := int64(1000)
			if err := f.st.SetDeviceProbe(d.ExtID, &used, "", nowUnix()); err != nil {
				t.Fatalf("SetDeviceProbe: %v", err)
			}
		}
	}
	ceil, _, known := f.sched.UsableVRAMCeiling(store.Requirements{
		GPUs: 1, VRAMEachMB: 26000, Model: "v100",
	})
	if !known || ceil != 30000 {
		t.Fatalf("dual-tenancy ceiling = (%d, %v), want (30000, true): resident demand must count back", ceil, known)
	}
}

func TestUsableCeilingAbstainsOnForeign(t *testing.T) {
	// Unknown never rejects: a foreign-occupied candidate card exits
	// outside jobd's control (its release is unknowable), so the gate
	// abstains even when the reading looks hopeless.
	f := newIdleProbedFixture(t)
	f.tp.SetProbe("h1", transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(2000),
				ForeignPIDs: []transport.ForeignProcess{{PID: 99, Name: "vllm", VRAMMB: 30000}}},
			{Key: "gpu1", Model: "RTX 3060", Runtime: "cuda",
				VRAMTotalMB: iptr(12288), VRAMFreeMB: iptr(11000),
				ForeignPIDs: []transport.ForeignProcess{}},
		},
	}, nil)
	if err := f.sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("re-register h1: %v", err)
	}
	if _, _, known := f.sched.UsableVRAMCeiling(store.Requirements{GPUs: 1, VRAMEachMB: 26000}); known {
		t.Fatal("ceiling known while a candidate card is foreign-occupied")
	}
}

func TestUsableCeilingAbstainsWithoutGpuDemand(t *testing.T) {
	f := newIdleProbedFixture(t)
	if _, _, known := f.sched.UsableVRAMCeiling(store.Requirements{GPUs: 0}); known {
		t.Fatal("ceiling known for a cpu-only job")
	}
	if _, _, known := f.sched.UsableVRAMCeiling(store.Requirements{GPUs: 1, VRAMEachMB: 0}); known {
		t.Fatal("ceiling known for a demand with no vram bound")
	}
}

func TestIdleCeilingYieldsWhenProbeUnknown(t *testing.T) {
	// Fail-safe guard: with the STOCK fixture the occupancy verdict is
	// nil (never probed => unknown), so a fresh idle reading does not
	// exist and the ceiling must NOT fire: the 12000MB 3060-pinned job
	// keeps the historical transient no_fit behavior.
	f := newFixture(t)
	id := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 12000, Tags: []string{"model:3060"},
	}, iptr(3600))
	if f.admit(t, baseNow)[id] {
		t.Fatal("job admitted onto a card with less free than demanded")
	}
	if got := f.why(t, id); got == "unsatisfiable" {
		t.Fatalf("idle-ceiling fired on a device with a NULL probe stamp")
	}
}

func TestIdleCeilingYieldsWhenCardOccupied(t *testing.T) {
	// The ceiling applies only to a card OBSERVED idle. While a job sits
	// on the matching card its future free is unknown (occupancy is
	// removable), so the head keeps the transient no_fit behavior.
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu1", Model: "RTX 3060", Runtime: "cuda",
				VRAMTotalMB: iptr(12288), VRAMFreeMB: iptr(11000),
				ForeignPIDs: []transport.ForeignProcess{}},
		},
	}
	f := newFixtureWith(t, inv)
	blocker := f.submit(t, jobSpec{gpus: 1, vramEachMB: 5000, estS: iptr(3600)})
	f.runToRunning(t, blocker, nowUnix()) // occupies the only 3060 row

	head := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 12000, Tags: []string{"model:3060"},
	}, iptr(3600))
	if f.admit(t, nowUnix())[head] {
		t.Fatal("head admitted onto the busy card")
	}
	if got := f.why(t, head); got == "unsatisfiable" {
		t.Fatalf("idle-ceiling fired while the matching card carries a running job")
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
