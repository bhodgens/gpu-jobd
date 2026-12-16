package scheduler_test

// Contract test gate for internal/scheduler (master.md C3, gate rows F7-F10).
//
// Tests ONLY: this package has no implementation files yet, so the suite
// fails RED on missing symbols (scheduler.New undefined) by design.
//
// Determinism: every scheduler call takes an explicit now timestamp
// (fixed unix-seconds UTC constants below); no time.Now, no sleeps.
// Reason strings asserted here are the stable documented set:
//
//	"no_fit", "fenced", "not_before", "depends_on", "blocked_by_lease"
//
// plus "unsatisfiable" (brief N). Consumed later by 02-gates-eta.md / the
// `why` surface.

import (
	"context"
	"fmt"
	"testing"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// Fixed clock ticks (unix seconds UTC). baseNow is the instant every
// admission/poll wave uses unless a test deliberately advances time.
const (
	baseNow   = int64(1_700_000_000)
	laterNow  = baseNow + 1001 // past a not_before of baseNow+1000
	afterPoll = baseNow + 10   // poll tick after a Finish
)

// Device ext_ids follow the documented `host:key` format
// (docs/data-model.md: `h1:gpu0`, `h1:gpu1`).
const (
	gpu0ID = "h1:gpu0" // V100:  total 32768 MB, free 30000 MB
	gpu1ID = "h1:gpu1" // RTX 3060: total 12288 MB, free 11000 MB
)

func iptr(v int64) *int64 { return &v }

// stableReason reports whether reason is one of the stable documented
// why-not-scheduled strings. (Brief N: "unsatisfiable" joins the set; the
// later reasons foreign_work/probe_stale/foreign_fit/runtime_mismatch are
// asserted directly by their own suites and were never added here; brief O
// adds capability_mismatch to the set because its own suite asserts the
// fixture helper's stable-string pin for mixed fleets.)
func stableReason(reason string) bool {
	switch reason {
	case "no_fit", "fenced", "not_before", "depends_on", "blocked_by_lease", "unsatisfiable", "capability_mismatch":
		return true
	}
	return false
}

// ---------------------------------------------------------------- fixture

type fixture struct {
	st    store.Store
	tp    *transport.Fake
	sched *scheduler.Scheduler
	seq   int // idempotency-key counter
}

// newFixture builds the standard single-host rig: :memory: store,
// transport.NewFake scripted with host "h1" (V100 32GB + RTX 3060 12GB +
// cpu pool), and a Scheduler with the host registered.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda", VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
			{Key: "gpu1", Model: "RTX 3060", Runtime: "cuda", VRAMTotalMB: iptr(12288), VRAMFreeMB: iptr(11000)},
		},
		CPUCores:   16,
		MemTotalMB: 64 * 1024,
	}
	return newFixtureWith(t, inv)
}

// newFixtureOneGPU is a 1-GPU fleet (V100 only) for fit-check tests.
func newFixtureOneGPU(t *testing.T) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda", VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
	}
	return newFixtureWith(t, inv)
}

func newFixtureWith(t *testing.T, inv transport.DeviceInventory) *fixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:) error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tp := transport.NewFake()
	tp.SetProbe("h1", inv, nil)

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
		Tags:           []string{"rack1"},
		ProbeIntervalS: 60,
		State:          "up",
	}); err != nil {
		t.Fatalf("RegisterHost(h1) error = %v", err)
	}
	return &fixture{st: st, tp: tp, sched: sched}
}

type jobSpec struct {
	gpus       int
	vramEachMB int64
	cpus       int
	estS       *int64
	sig        string
	notBefore  *int64
	dependsOn  *int64
	mayPreempt []string
}

func (f *fixture) submit(t *testing.T, s jobSpec) int64 {
	t.Helper()
	f.seq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: fmt.Sprintf("ik-%d", f.seq),
		Queue:          "gpu",
		Req: store.Requirements{
			GPUs:       s.gpus,
			VRAMEachMB: s.vramEachMB,
			CPUs:       s.cpus,
		},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		EstDurationS:   s.estS,
		Signature:      s.sig,
		NotBefore:      s.notBefore,
		DependsOn:      s.dependsOn,
		MayPreemptTags: s.mayPreempt,
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob(seq=%d) error = %v", f.seq, err)
	}
	return id
}

// admit runs AdmitOnce at now and returns the set of admitted job ids.
func (f *fixture) admit(t *testing.T, now int64) map[int64]bool {
	t.Helper()
	ctx := context.Background()
	ids, err := f.sched.AdmitOnce(ctx, now)
	if err != nil {
		t.Fatalf("AdmitOnce(now=%d) error = %v", now, err)
	}
	set := make(map[int64]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func (f *fixture) poll(t *testing.T, now int64) {
	t.Helper()
	if err := f.sched.PollOnce(context.Background(), now); err != nil {
		t.Fatalf("PollOnce(now=%d) error = %v", now, err)
	}
}

func (f *fixture) state(t *testing.T, id int64) string {
	t.Helper()
	j, err := f.st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob(%d) error = %v", id, err)
	}
	return j.State
}

// requireState fails the test unless job id is in one of the given states.
func (f *fixture) requireState(t *testing.T, id int64, want ...string) {
	t.Helper()
	got := f.state(t, id)
	for _, w := range want {
		if got == w {
			return
		}
	}
	t.Fatalf("job %d state = %q, want one of %v", id, got, want)
}

// why calls WhyNotScheduled and fails if the reason is not one of the
// stable documented strings; returns the reason for exact pinning.
func (f *fixture) why(t *testing.T, id int64) string {
	t.Helper()
	reason, err := f.sched.WhyNotScheduled(id)
	if err != nil {
		t.Fatalf("WhyNotScheduled(%d) error = %v", id, err)
	}
	if !stableReason(reason) {
		t.Fatalf("WhyNotScheduled(%d) = %q, want a stable reason string (no_fit|fenced|not_before|depends_on|blocked_by_lease|unsatisfiable)", id, reason)
	}
	return reason
}

// runToRunning admits job id at now and drives it to running via PollOnce,
// returning the remote pid recorded on the job.
func (f *fixture) runToRunning(t *testing.T, id int64, now int64) int {
	t.Helper()
	if !f.admit(t, now)[id] {
		t.Fatalf("job %d not admitted at now=%d", id, now)
	}
	f.poll(t, now)
	f.requireState(t, id, "running")
	j, err := f.st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob(%d) error = %v", id, err)
	}
	if j.RemotePID == nil {
		t.Fatalf("job %d has nil RemotePID after launch", id)
	}
	return *j.RemotePID
}

// ---------------------------------------------------------------- F7: FIFO + fit

// TestAdmitFIFO: three jobs (A 29GB -> V100 only, B 10GB, C 10GB) on a
// 32GB+12GB host. A first-fit FIFO onto GPU0, B onto GPU1, C stays queued
// (no free capacity).
func TestAdmitFIFO(t *testing.T) {
	f := newFixture(t)

	a := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000})
	b := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})
	c := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})

	admitted := f.admit(t, baseNow)

	if !admitted[a] || !admitted[b] {
		t.Fatalf("AdmitOnce admitted %v, want A(%d) and B(%d)", admitted, a, b)
	}
	if admitted[c] {
		t.Fatalf("job C(%d) admitted but both GPUs are fully leased; want queued", c)
	}

	ja, err := f.st.GetJob(a)
	if err != nil {
		t.Fatalf("GetJob(%d) error = %v", a, err)
	}
	if len(ja.DeviceIDs) != 1 || ja.DeviceIDs[0] != gpu0ID {
		t.Fatalf("job A devices = %v, want [%s] (first-fit FIFO onto V100)", ja.DeviceIDs, gpu0ID)
	}
	jb, err := f.st.GetJob(b)
	if err != nil {
		t.Fatalf("GetJob(%d) error = %v", b, err)
	}
	if len(jb.DeviceIDs) != 1 || jb.DeviceIDs[0] != gpu1ID {
		t.Fatalf("job B devices = %v, want [%s]", jb.DeviceIDs, gpu1ID)
	}
	f.requireState(t, c, "queued")
	// C has no free capacity; reason must be a stable string
	// (no_fit or blocked_by_lease depending on lease-vs-capacity view).
	f.why(t, c)
}

// TestFitCheck: fit requirements that cannot be satisfied keep jobs queued.
func TestFitCheck(t *testing.T) {
	t.Run("two GPUs on a one-GPU fleet stays queued", func(t *testing.T) {
		f := newFixtureOneGPU(t)
		id := f.submit(t, jobSpec{gpus: 2, vramEachMB: 10000})
		if admitted := f.admit(t, baseNow); admitted[id] {
			t.Fatalf("job %d (needs 2 GPUs) admitted on a 1-GPU fleet", id)
		}
		f.requireState(t, id, "queued")
		if got := f.why(t, id); got != "no_fit" {
			t.Fatalf("WhyNotScheduled = %q, want \"no_fit\"", got)
		}
	})

	// SANCTIONED (brief N): this assertion encoded the OLD no_fit
	// classification of a head whose VRAM demand exceeds every known card
	// total. That is precisely the static-unsatisfiable case brief N
	// moves to its own stable reason (and out of the backfill-blocker
	// role); the demand itself is unchanged.
	t.Run("VRAM demand above any device stays queued", func(t *testing.T) {
		f := newFixture(t)
		id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 64000})
		if admitted := f.admit(t, baseNow); admitted[id] {
			t.Fatalf("job %d (64GB VRAM each) admitted; no device has that much", id)
		}
		f.requireState(t, id, "queued")
		if got := f.why(t, id); got != "unsatisfiable" {
			t.Fatalf("WhyNotScheduled = %q, want \"unsatisfiable\" (brief N static filter)", got)
		}
	})
}

// ---------------------------------------------------------------- F7: backfill

// TestBackfillDoesNotStarve: a 4h job runs on the only V100; a 3h job
// queued behind it holds the line; a 1h backfill job that fits elsewhere
// starts early. A 5h backfill job (longer than the blocker's 4h remaining)
// must NOT be admitted - the backfill guard is asserted explicitly.
func TestBackfillDoesNotStarve(t *testing.T) {
	f := newFixture(t)

	// 4h running job on the V100 (GPU0).
	blocker := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(4 * 3600)})
	f.runToRunning(t, blocker, baseNow)

	// 3h job queued behind the blocker; needs the busy V100.
	held := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(3 * 3600)})

	// 1h backfill candidate: fits the free RTX 3060, shorter than the
	// blocker's remaining 4h.
	backfill := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000, estS: iptr(1 * 3600)})

	// 5h candidate: fits the RTX 3060 too, but its estimate exceeds the
	// blocker's remaining time, so backfill must refuse it.
	tooLong := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000, estS: iptr(5 * 3600)})

	admitted := f.admit(t, baseNow)

	if !admitted[backfill] {
		t.Fatalf("backfill job %d (1h est) not admitted; want it to run early", backfill)
	}
	if admitted[held] {
		t.Fatalf("held 3h job %d admitted; the blocker's position must hold", held)
	}
	if admitted[tooLong] {
		t.Fatalf("backfill guard violated: job %d (5h est > 4h blocker remaining) admitted", tooLong)
	}

	f.requireState(t, backfill, "admitted", "running")
	f.requireState(t, held, "queued")
	f.requireState(t, tooLong, "queued")

	// The held job is behind a lease on its only fitting device; the
	// too-long job was refused by the backfill guard. Both reasons come
	// from the stable set.
	f.why(t, held)
	f.why(t, tooLong)
}

// ---------------------------------------------------------------- F8: fence + max_concurrent

// TestFenceBlocksAdmission: a fence on GPU0 stops admission to that device
// (WhyNotScheduled cites "fenced") while GPU0's neighbour still admits.
func TestFenceBlocksAdmission(t *testing.T) {
	f := newFixture(t)

	if _, err := f.st.SetFence(store.Fence{
		DeviceIDs: []string{gpu0ID},
		Reason:    "test: gpu0 fenced",
		Actor:     "tester",
		State:     "active",
	}); err != nil {
		t.Fatalf("SetFence(gpu0) error = %v", err)
	}

	vramJob := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000}) // only fits V100/GPU0
	other := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})   // fits RTX 3060/GPU1

	admitted := f.admit(t, baseNow)

	if admitted[vramJob] {
		t.Fatalf("job %d admitted onto fenced device %s", vramJob, gpu0ID)
	}
	if !admitted[other] {
		t.Fatalf("job %d not admitted; fence on %s must not block %s", other, gpu0ID, gpu1ID)
	}
	f.requireState(t, vramJob, "queued")
	if got := f.why(t, vramJob); got != "fenced" {
		t.Fatalf("WhyNotScheduled = %q, want \"fenced\"", got)
	}
}

// TestMaxConcurrent: device max_concurrent=1 with an active
// (non-interruptible) lease - no second job admits onto that device.
func TestMaxConcurrent(t *testing.T) {
	f := newFixture(t)

	leaseID, err := f.st.CreateLease(store.Lease{
		Holder:     "external-agent",
		DeviceIDs:  []string{gpu0ID},
		Tags:       nil, // non-interruptible
		AcquiredAt: baseNow,
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease(gpu0) error = %v", err)
	}
	_ = leaseID

	id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000}) // only fits the leased V100
	if admitted := f.admit(t, baseNow); admitted[id] {
		t.Fatalf("job %d admitted onto %s despite exclusive lease at max_concurrent=1", id, gpu0ID)
	}
	f.requireState(t, id, "queued")
	if got := f.why(t, id); got != "blocked_by_lease" {
		t.Fatalf("WhyNotScheduled = %q, want \"blocked_by_lease\"", got)
	}
}

// ---------------------------------------------------------------- F9: gates

// TestNotBeforeGate: not_before=now+1000 holds the job's queue position but
// blocks start until the gate passes.
func TestNotBeforeGate(t *testing.T) {
	f := newFixture(t)

	id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000, notBefore: iptr(baseNow + 1000)})

	if admitted := f.admit(t, baseNow); admitted[id] {
		t.Fatalf("job %d admitted at now=%d before its not_before=%d", id, baseNow, baseNow+1000)
	}
	f.requireState(t, id, "queued")
	if got := f.why(t, id); got != "not_before" {
		t.Fatalf("WhyNotScheduled = %q, want \"not_before\"", got)
	}

	if admitted := f.admit(t, laterNow); !admitted[id] {
		t.Fatalf("job %d not admitted at now=%d though not_before has passed", id, laterNow)
	}
	f.requireState(t, id, "admitted", "running")
}

// TestDependsOnGate: depends_on holds the job until the dependency reaches
// a terminal state (driven via Finish + PollOnce).
func TestDependsOnGate(t *testing.T) {
	f := newFixture(t)

	dep := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(600)})
	depPID := f.runToRunning(t, dep, baseNow)

	id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000, dependsOn: iptr(dep)})

	if admitted := f.admit(t, baseNow); admitted[id] {
		t.Fatalf("job %d admitted while dependency %d is still running", id, dep)
	}
	f.requireState(t, id, "queued")
	if got := f.why(t, id); got != "depends_on" {
		t.Fatalf("WhyNotScheduled = %q, want \"depends_on\"", got)
	}

	// Dependency finishes: Fake.Finish + PollOnce drives it terminal.
	f.tp.Finish(depPID, 0)
	f.poll(t, afterPoll)
	f.requireState(t, dep, "done")

	if admitted := f.admit(t, afterPoll); !admitted[id] {
		t.Fatalf("job %d not admitted after dependency %d reached done", id, dep)
	}
	f.requireState(t, id, "admitted", "running")
}

// TestPreemptInterruptibleLease: a job whose requirements collide with an
// interruptible lease and that declares may_preempt=["interruptible"]
// triggers preemption (event + lease revoked) and is admitted; a
// non-interruptible lease is never preempted and the job stays queued.
func TestPreemptInterruptibleLease(t *testing.T) {
	t.Run("interruptible lease is preempted", func(t *testing.T) {
		f := newFixture(t)

		leaseID, err := f.st.CreateLease(store.Lease{
			Holder:     "agent-1",
			DeviceIDs:  []string{gpu1ID},
			Tags:       []string{"interruptible"},
			AcquiredAt: baseNow,
			State:      "held",
		})
		if err != nil {
			t.Fatalf("CreateLease(interruptible gpu1) error = %v", err)
		}

		id := f.submit(t, jobSpec{
			gpus:       1,
			vramEachMB: 10000,
			mayPreempt: []string{"interruptible"},
		})

		if admitted := f.admit(t, baseNow); !admitted[id] {
			t.Fatalf("front job %d with may_preempt=[interruptible] not admitted", id)
		}
		f.requireState(t, id, "admitted", "running")

		// The preempted lease must no longer be active.
		leases, err := f.st.ActiveLeases()
		if err != nil {
			t.Fatalf("ActiveLeases error = %v", err)
		}
		for _, l := range leases {
			if l.ID == leaseID && l.State == "held" {
				t.Fatalf("lease %d still held after preemption", leaseID)
			}
		}

		// Preemption must be audited: preempt_requested on the lease.
		events, err := f.st.EventsFor("lease", leaseID)
		if err != nil {
			t.Fatalf("EventsFor(lease,%d) error = %v", leaseID, err)
		}
		sawPreempt := false
		for _, e := range events {
			if e.Type == "preempt_requested" {
				sawPreempt = true
			}
		}
		if !sawPreempt {
			t.Fatalf("no preempt_requested event on lease %d (events: %+v)", leaseID, events)
		}
	})

	t.Run("non-interruptible lease is not preempted", func(t *testing.T) {
		f := newFixture(t)

		if _, err := f.st.CreateLease(store.Lease{
			Holder:     "agent-2",
			DeviceIDs:  []string{gpu1ID},
			Tags:       nil, // NOT interruptible
			AcquiredAt: baseNow,
			State:      "held",
		}); err != nil {
			t.Fatalf("CreateLease(gpu1) error = %v", err)
		}

		id := f.submit(t, jobSpec{
			gpus:       1,
			vramEachMB: 10000,
			mayPreempt: []string{"interruptible"},
		})

		if admitted := f.admit(t, baseNow); admitted[id] {
			t.Fatalf("job %d admitted by preempting a non-interruptible lease", id)
		}
		f.requireState(t, id, "queued")
		if got := f.why(t, id); got != "blocked_by_lease" {
			t.Fatalf("WhyNotScheduled = %q, want \"blocked_by_lease\"", got)
		}
	})
}

// ---------------------------------------------------------------- F10: ETA

// TestEstimatePosition: with a running blocker and two queued jobs, the
// first queued job reports Position=2, QueueDepth=3, a non-empty blocker
// list, and a projected start of now+1800.
func TestEstimatePosition(t *testing.T) {
	f := newFixture(t)

	running := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(1800)})
	f.runToRunning(t, running, baseNow)

	queued2 := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(10800)})
	queued3 := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(7200)})
	_ = queued3

	est, err := f.sched.Estimate(queued2)
	if err != nil {
		t.Fatalf("Estimate(%d) error = %v", queued2, err)
	}
	if est.Position != 2 {
		t.Fatalf("Estimate.Position = %d, want 2", est.Position)
	}
	if est.QueueDepth != 3 {
		t.Fatalf("Estimate.QueueDepth = %d, want 3 (1 running + 2 queued)", est.QueueDepth)
	}
	if len(est.Blockers) == 0 {
		t.Fatalf("Estimate.Blockers empty; the running job must block queued2")
	}
	if est.Blockers[0].JobID != running {
		t.Fatalf("Blockers[0].JobID = %d, want %d", est.Blockers[0].JobID, running)
	}
	// Started exactly at baseNow, so the full 1800s remain.
	if est.Blockers[0].EstRemainingS != 1800 {
		t.Fatalf("Blockers[0].EstRemainingS = %d, want 1800", est.Blockers[0].EstRemainingS)
	}
	if est.ProjectedStartS == nil {
		t.Fatalf("Estimate.ProjectedStartS nil; want %d", baseNow+1800)
	}
	if *est.ProjectedStartS != baseNow+1800 {
		t.Fatalf("ProjectedStartS = %d, want %d (now + blocker remaining 1800)", *est.ProjectedStartS, baseNow+1800)
	}
}

// TestEstimateMedianProjection: when the blocker has no est_duration_s but
// duration samples exist for its signature, the projection uses the median.
func TestEstimateMedianProjection(t *testing.T) {
	f := newFixture(t)

	// Running job with signature but no user estimate.
	running := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, sig: "train"})
	pid := f.runToRunning(t, running, baseNow)
	_ = pid

	// Duration history for the signature: median of {500, 700} = 600.
	if err := f.st.AddDurationSample("train", 500, running, baseNow); err != nil {
		t.Fatalf("AddDurationSample(500) error = %v", err)
	}
	if err := f.st.AddDurationSample("train", 700, running, baseNow); err != nil {
		t.Fatalf("AddDurationSample(700) error = %v", err)
	}
	med, err := f.st.DurationMedian("train")
	if err != nil {
		t.Fatalf("DurationMedian(train) error = %v", err)
	}
	if med == nil || *med != 600 {
		t.Fatalf("DurationMedian(train) = %v, want 600", med)
	}

	queued := f.submit(t, jobSpec{gpus: 1, vramEachMB: 29000, estS: iptr(600)})

	est, err := f.sched.Estimate(queued)
	if err != nil {
		t.Fatalf("Estimate(%d) error = %v", queued, err)
	}
	if len(est.Blockers) == 0 {
		t.Fatalf("Estimate.Blockers empty; want the running job as blocker")
	}
	if est.Blockers[0].EstRemainingS != 600 {
		t.Fatalf("Blockers[0].EstRemainingS = %d, want 600 (signature median, est unset)", est.Blockers[0].EstRemainingS)
	}
	if est.ProjectedStartS == nil {
		t.Fatalf("Estimate.ProjectedStartS nil; want %d", baseNow+600)
	}
	if *est.ProjectedStartS != baseNow+600 {
		t.Fatalf("ProjectedStartS = %d, want %d (projection from median 600)", *est.ProjectedStartS, baseNow+600)
	}
}
