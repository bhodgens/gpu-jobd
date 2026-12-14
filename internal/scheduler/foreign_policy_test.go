package scheduler_test

// foreign_policy_test.go covers brief P (new file only — committed gate
// files untouched): the three foreign occupancy policies on a
// foreign-occupied card (probe fresh, 30000MB free):
//   - fit (default since 2026-12-14, brief R): admits when live free -
//     margin >= vram_each_mb, refuses with the NEW stable reason
//     'foreign_fit' (contract detail template) when the headroom is
//     short, refuses probe_stale when the verdict is stale,
//   - block (explicit opt-out): unchanged fail-safe foreign_work refusal,
//   - ignore: skips the foreign check entirely (old allow_foreign),
//   - legacy Requirements.AllowForeign=true still behaves as ignore,
//   - leases and max_concurrent STILL bind under fit (the gpu-box-2
//     one-HIP-process rule survives),
//   - foreign_fit does not suppress backfill (foreign-hold semantics).

import (
	"strings"
	"testing"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// newFPPolicyFixture: single V100 (30000MB free) with a fresh foreign
// process (2000MB used, pid summary pinned).
func newFPPolicyFixture(t *testing.T, staleAfter int) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000),
				ForeignPIDs: []transport.ForeignProcess{{PID: 777, Name: "vllm", VRAMMB: 2000}}},
		},
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tp := transport.NewFake()
	tp.SetProbe("h1", inv, nil)
	opts := scheduler.Options{
		ProbeIntervalS: 60, PollIntervalS: 1, GraceTermS: 1,
		Backfill: true, StaleProbeS: 300,
	}
	if staleAfter > 0 {
		opts.StaleProbeS = staleAfter
	}
	sched := scheduler.New(st, tp, opts)
	if err := sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("RegisterHost error = %v", err)
	}
	return &fixture{st: st, tp: tp, sched: sched}
}

// submitPolicy creates a queued job with an explicit foreign_policy.
func submitPolicy(t *testing.T, f *fixture, policy string, margin, vramEach int64) int64 {
	t.Helper()
	f.seq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: "fp-" + policy + "-" + string(rune('a'+f.seq)),
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: vramEach},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		State:          "queued",
		ForeignPolicy:  policy,
		FitMarginMB:    margin,
	})
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	return id
}

// ---------------------------------------------------------------- policies

func TestForeignPolicyBlockUnchanged(t *testing.T) {
	f := newFPPolicyFixture(t, 0)
	id := submitPolicy(t, f, "block", 0, 10000)
	if admitted := f.admit(t, nowUnix()); admitted[id] {
		t.Fatal("block-policy job admitted onto a foreign-occupied device")
	}
	got, _ := f.sched.WhyNotScheduled(id)
	if got != "foreign_work" {
		t.Fatalf("why = %q, want foreign_work (block semantics unchanged)", got)
	}
	detail, _ := f.sched.WhyDetail(id)
	if !containsStr(detail, "pid 777 vllm 2000MB") {
		t.Fatalf("detail %q lacks the foreign pid summary", detail)
	}
}

func TestForeignPolicyDefaultIsFit(t *testing.T) {
	// Default changed 2026-12-14 (brief R): CreateJob normalizes '' -> fit,
	// so a default-policy job with sufficient live-free headroom admits
	// onto a foreign-occupied card, and one short of headroom refuses with
	// foreign_fit (not foreign_work).
	f := newFPPolicyFixture(t, 0)
	f.seq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: "fp-default-fit",
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 10000},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	if j, err := f.st.GetJob(id); err != nil || j.ForeignPolicy != "fit" {
		t.Fatalf("default row policy = %v (%v), want fit", j, err)
	}
	if admitted := f.admit(t, nowUnix()); !admitted[id] {
		w, _ := f.sched.WhyNotScheduled(id)
		t.Fatalf("default-policy (fit) job not admitted despite headroom (why=%q)", w)
	}
	// Explicit 'block' remains the disable: refused as foreign_work.
	f2 := newFPPolicyFixture(t, 0)
	bid := submitPolicy(t, f2, "block", 0, 10000)
	if admitted := f2.admit(t, nowUnix()); admitted[bid] {
		t.Fatal("explicit block-policy job admitted onto a foreign-occupied device")
	}
	if got, _ := f2.sched.WhyNotScheduled(bid); got != "foreign_work" {
		t.Fatalf("why = %q, want foreign_work (explicit block honored)", got)
	}
}

func TestForeignPolicyFitAdmits(t *testing.T) {
	// 30000 free, margin 2048, needs 27000: 30000-2048 >= 27000 -> admit.
	f := newFPPolicyFixture(t, 0)
	id := submitPolicy(t, f, "fit", 2048, 27000)
	if admitted := f.admit(t, nowUnix()); !admitted[id] {
		w, _ := f.sched.WhyNotScheduled(id)
		t.Fatalf("fit job not admitted despite headroom (why=%q)", w)
	}
	j, _ := f.st.GetJob(id)
	if len(j.DeviceIDs) != 1 || j.DeviceIDs[0] != "h1:gpu0" {
		t.Fatalf("fit job placed on %v, want h1:gpu0", j.DeviceIDs)
	}
}

func TestForeignPolicyFitDefaultMargin(t *testing.T) {
	// Margin unset on the job -> store default 2048: needs 28000 > 30000-2048
	// -> refused foreign_fit; needs 27952 == 30000-2048 -> admitted.
	f := newFPPolicyFixture(t, 0)
	big := submitPolicy(t, f, "fit", 0, 28000)
	if admitted := f.admit(t, nowUnix()); admitted[big] {
		t.Fatal("fit job admitted beyond the default-margin headroom")
	}
	if got, _ := f.sched.WhyNotScheduled(big); got != "foreign_fit" {
		t.Fatalf("why = %q, want foreign_fit", got)
	}
}

func TestForeignPolicyFitRefusesShortHeadroom(t *testing.T) {
	// 30000 free, margin 4096 -> headroom 25904; needs 26000 -> foreign_fit
	// with the contract detail template.
	f := newFPPolicyFixture(t, 0)
	id := submitPolicy(t, f, "fit", 4096, 26000)
	if admitted := f.admit(t, nowUnix()); admitted[id] {
		t.Fatal("fit job admitted with insufficient live-free minus margin")
	}
	got, _ := f.sched.WhyNotScheduled(id)
	if got != "foreign_fit" {
		t.Fatalf("why = %q, want foreign_fit", got)
	}
	detail, _ := f.sched.WhyDetail(id)
	want := "candidate h1:gpu0: needs 26000MB + margin 4096MB, live free 30000MB (foreign pids: pid 777 vllm 2000MB)"
	if !strings.Contains(detail, want) {
		t.Fatalf("detail %q does not carry the contract template %q", detail, want)
	}
}

func TestForeignPolicyFitStaleProbeStaysProbeStale(t *testing.T) {
	// Contract: stale/unknown probe under fit => reason probe_stale
	// (fail-safe unchanged). Drive the tick past the 300s freshness window.
	f := newFPPolicyFixture(t, 300)
	id := submitPolicy(t, f, "fit", 1, 1000) // margin trivially satisfied
	now := nowUnix() + 5000                  // deeply stale verdict
	if admitted := f.admit(t, now); admitted[id] {
		t.Fatal("fit job admitted onto a STALE foreign verdict")
	}
	got, _ := f.sched.WhyNotScheduled(id)
	if got != "probe_stale" {
		t.Fatalf("why = %q, want probe_stale (freshness rule unchanged under fit)", got)
	}
}

func TestForeignPolicyIgnoreAdmits(t *testing.T) {
	// ignore = old allow_foreign: skips the foreign check entirely, even
	// with a stale verdict and zero headroom on paper (vram larger than
	// free is still the vramOK gate: free is 30000, needs 10000 fits).
	f := newFPPolicyFixture(t, 300)
	id := submitPolicy(t, f, "ignore", 0, 10000)
	now := nowUnix() + 5000 // stale territory: ignore must not care
	if admitted := f.admit(t, now); !admitted[id] {
		w, _ := f.sched.WhyNotScheduled(id)
		t.Fatalf("ignore job not admitted (why=%q); ignore skips the foreign check", w)
	}
}

func TestForeignPolicyLegacyAllowForeignIsIgnore(t *testing.T) {
	// Pre-007 shape: no ForeignPolicy column value, Requirements.AllowForeign
	// -> ignore semantics (CreateJob maps it; the scheduler falls back too).
	f := newFPPolicyFixture(t, 0)
	f.seq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: "fp-legacy",
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 10000, AllowForeign: true},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	if admitted := f.admit(t, nowUnix()); !admitted[id] {
		w, _ := f.sched.WhyNotScheduled(id)
		t.Fatalf("legacy allow_foreign job not admitted (why=%q)", w)
	}
	// The store persisted the mapping, not an empty policy.
	j, _ := f.st.GetJob(id)
	if j.ForeignPolicy != "ignore" {
		t.Fatalf("stored policy = %q, want ignore", j.ForeignPolicy)
	}
}

// ---------------------------------------------------------------- leases + concurrency still bind

func TestForeignPolicyFitStillHonorsLease(t *testing.T) {
	f := newFPPolicyFixture(t, 0)
	if _, err := f.st.CreateLease(store.Lease{
		Holder: "someone", DeviceIDs: []string{"h1:gpu0"}, AcquiredAt: nowUnix(), State: "held",
	}); err != nil {
		t.Fatalf("CreateLease error = %v", err)
	}
	id := submitPolicy(t, f, "fit", 1, 1000)
	if admitted := f.admit(t, nowUnix()); admitted[id] {
		t.Fatal("fit job admitted onto a leased device — leases must still bind")
	}
	if got, _ := f.sched.WhyNotScheduled(id); got != "blocked_by_lease" {
		t.Fatalf("why = %q, want blocked_by_lease", got)
	}
}

func TestForeignPolicyFitStillHonorsMaxConcurrent(t *testing.T) {
	// max_concurrent=1 on the card: the first fit job takes it; a second
	// fit job (the gpu-box-2 one-HIP-process rule) refuses as blocked_by_lease.
	f := newFPPolicyFixture(t, 0)
	first := submitPolicy(t, f, "fit", 1, 1000)
	if admitted := f.admit(t, nowUnix()); !admitted[first] {
		t.Fatal("first fit job not admitted")
	}
	f.poll(t, nowUnix()+1)
	second := submitPolicy(t, f, "fit", 1, 1000)
	if admitted := f.admit(t, nowUnix()+2); admitted[second] {
		t.Fatal("second fit job admitted past max_concurrent — concurrency must still bind")
	}
	if got, _ := f.sched.WhyNotScheduled(second); got != "blocked_by_lease" {
		t.Fatalf("why = %q, want blocked_by_lease", got)
	}
}

// ---------------------------------------------------------------- backfill parity

func TestForeignFitDoesNotSuppressBackfill(t *testing.T) {
	// Head (10GB) refused foreign_fit on the occupied card... we need a
	// second card for the backfill. Two GPUs: gpu0 foreign-occupied (fresh,
	// 30000 free), gpu1 free and idle (5000 free). Head needs 26000 with a
	// big margin -> foreign_fit; a LONG backfill job fits gpu1 -> must
	// still admit (foreign holds never become capacity blockers).
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000),
				ForeignPIDs: []transport.ForeignProcess{{PID: 777, Name: "vllm", VRAMMB: 2000}}},
			{Key: "gpu1", Model: "RTX 3060", Runtime: "cuda",
				VRAMTotalMB: iptr(12288), VRAMFreeMB: iptr(5000)},
		},
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tp := transport.NewFake()
	tp.SetProbe("h1", inv, nil)
	sched := scheduler.New(st, tp, scheduler.Options{
		ProbeIntervalS: 60, PollIntervalS: 1, GraceTermS: 1,
		Backfill: true, StaleProbeS: 300,
	})
	if err := sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("RegisterHost error = %v", err)
	}
	f := &fixture{st: st, tp: tp, sched: sched}

	head := submitPolicy(t, f, "fit", 6000, 25000) // only gpu0 viable: 30000-6000 < 25000 -> foreign_fit
	behind := submitPolicy(t, f, "block", 0, 4000) // fits idle gpu1, longer est than head
	// give the head a SHORT estimate so a capacity blocker would reject
	// the long backfill: set est via direct mutator-free create instead.
	front, _ := f.st.QueueFront("gpu")
	if len(front) != 2 || front[0].ID != head {
		t.Fatalf("QueueFront = %v, want head first", front)
	}
	if err := f.st.TransitionJob(head, "queued", "queued", 0,
		func(j *store.Job) { e := int64(60); j.EstDurationS = &e }); err != nil {
		t.Fatalf("stamp head estimate error = %v", err)
	}
	if err := f.st.TransitionJob(behind, "queued", "queued", 0,
		func(j *store.Job) { e := int64(7200); j.EstDurationS = &e }); err != nil {
		t.Fatalf("stamp behind estimate error = %v", err)
	}

	admitted := f.admit(t, nowUnix())
	if admitted[head] {
		t.Fatal("head admitted despite foreign_fit short headroom")
	}
	if got, _ := sched.WhyNotScheduled(head); got != "foreign_fit" {
		t.Fatalf("head why = %q, want foreign_fit", got)
	}
	if !admitted[behind] {
		w, _ := sched.WhyNotScheduled(behind)
		t.Fatalf("backfill job %d not admitted (why %q); foreign_fit must not suppress backfill like foreign_work", behind, w)
	}
}
