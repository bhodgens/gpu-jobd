package scheduler_test

// runtime_test.go covers brief M: requirements.runtime device matching.
//   - '' = any runtime (unchanged placement),
//   - 'cuda'/'rocm'/'none' exact-match the device's probe runtime,
//   - a job whose only VRAM-viable candidates run another runtime is
//     refused with the stable reason 'runtime_mismatch' and the device
//     runtime named in the detail,
//   - the gate applies through the CPU-only path boundary (gpu devices
//     only; need==0 jobs place on hosts, not cards),
//   - runtime_mismatch never becomes a capacity blocker (backfill past it).

import (
	"strings"
	"testing"

	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// newMixedRuntimeFixture: h1 has one cuda card (gpu0, 30000MB free) and
// one rocm card (gpu1, 30000MB free).
func newMixedRuntimeFixture(t *testing.T) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
			{Key: "gpu1", Model: "R9700", Runtime: "rocm",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
		CPUCores:   16,
		MemTotalMB: 65536,
	}
	return newFixtureWith(t, inv)
}

// submitRuntime creates a 1-GPU queued job declaring requirements.runtime.
func submitRuntime(t *testing.T, f *fixture, runtime string) int64 {
	t.Helper()
	f.seq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: "rt-" + runtime + "-" + string(rune('a'+f.seq)),
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 10000, Runtime: runtime},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob(runtime=%q): %v", runtime, err)
	}
	return id
}

// admittedDevice returns the single device ext_id the job landed on.
func admittedDevice(t *testing.T, f *fixture, id int64) string {
	t.Helper()
	j, err := f.st.GetJob(id)
	if err != nil || j == nil {
		t.Fatalf("GetJob(%d): %v", id, err)
	}
	if len(j.DeviceIDs) != 1 {
		t.Fatalf("job %d device_ids = %v, want exactly 1", id, j.DeviceIDs)
	}
	return j.DeviceIDs[0]
}

func TestRuntimeAnyMatchesAnyCard(t *testing.T) {
	f := newMixedRuntimeFixture(t)
	id := submitRuntime(t, f, "")
	if !f.admit(t, nowUnix())[id] {
		t.Fatal("empty-runtime job refused on a mixed-runtime fleet")
	}
	// Store order: the cuda card is considered first.
	if got := admittedDevice(t, f, id); got != "h1:gpu0" {
		t.Fatalf("placed on %s, want h1:gpu0", got)
	}
}

func TestRuntimeExactMatchPlacement(t *testing.T) {
	for _, want := range []struct{ runtime, device string }{
		{"cuda", "h1:gpu0"},
		{"rocm", "h1:gpu1"},
	} {
		f := newMixedRuntimeFixture(t)
		id := submitRuntime(t, f, want.runtime)
		if !f.admit(t, nowUnix())[id] {
			t.Fatalf("%s job refused on a fleet with a %s card", want.runtime, want.runtime)
		}
		if got := admittedDevice(t, f, id); got != want.device {
			t.Fatalf("%s job placed on %s, want %s", want.runtime, got, want.device)
		}
	}
}

func TestRuntimeMismatchRefusal(t *testing.T) {
	// Single cuda card; a rocm job can never run there.
	f := newFixtureOneGPU(t)
	id := submitRuntime(t, f, "rocm")
	if f.admit(t, nowUnix())[id] {
		t.Fatal("rocm job admitted onto a cuda-only card")
	}
	reason, err := f.sched.WhyNotScheduled(id)
	if err != nil {
		t.Fatalf("WhyNotScheduled: %v", err)
	}
	if reason != "runtime_mismatch" {
		t.Fatalf("why = %q, want runtime_mismatch", reason)
	}
	detail, err := f.sched.WhyDetail(id)
	if err != nil {
		t.Fatalf("WhyDetail: %v", err)
	}
	// The detail names the candidate and the DEVICE runtime (store data).
	if !strings.Contains(detail, "h1:gpu0") || !strings.Contains(detail, `"cuda"`) ||
		!strings.Contains(detail, `"rocm"`) {
		t.Fatalf("why detail = %q, want candidate id + device runtime + requested runtime", detail)
	}
}

func TestRuntimeNoneDoesNotMatchGPU(t *testing.T) {
	// 'none' exact-matches only runtime=='none' devices; gpu cards here
	// are cuda/rocm, so a none job is refused with runtime_mismatch.
	f := newMixedRuntimeFixture(t)
	id := submitRuntime(t, f, "none")
	if f.admit(t, nowUnix())[id] {
		t.Fatal("runtime=none job admitted onto cuda/rocm cards")
	}
	if reason, _ := f.sched.WhyNotScheduled(id); reason != "runtime_mismatch" {
		t.Fatalf("why = %q, want runtime_mismatch", reason)
	}
}

func TestRuntimeMismatchDoesNotBlockBackfill(t *testing.T) {
	// One cuda card. Head job wants rocm (runtime-mismatched forever);
	// the second job wants cuda and must backfill past it.
	f := newFixtureOneGPU(t)
	head := submitRuntime(t, f, "rocm")
	tail := submitRuntime(t, f, "cuda")
	admitted := f.admit(t, nowUnix())
	if admitted[head] {
		t.Fatal("rocm head job admitted onto cuda card")
	}
	if !admitted[tail] {
		t.Fatal("cuda job did not backfill past a runtime_mismatch head " +
			"(hardware exclusion must never become a capacity blocker)")
	}
}

func TestRuntimeMismatchLeasePreemptionSkipsIncapableCard(t *testing.T) {
	// A may_preempt cuda job at the queue front with an interruptible
	// lease on a ROCM card: the card can never host the job, so the
	// lease must NOT be preempted over it (viableCandidate runtime gate)
	// and the job waits instead.
	f := newFixtureWith(t, transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu1", Model: "R9700", Runtime: "rocm",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
	})
	leaseID, err := f.st.CreateLease(store.Lease{
		Holder:     "rocm-holder",
		DeviceIDs:  []string{"h1:gpu1"},
		Tags:       []string{"interruptible"},
		AcquiredAt: nowUnix(),
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease: %v", err)
	}
	f.seq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: "rt-preempt",
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, Runtime: "cuda"},
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		MayPreemptTags: []string{"interruptible"},
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if f.admit(t, nowUnix())[id] {
		t.Fatal("cuda may_preempt job admitted on a rocm-only fleet")
	}
	leases, err := f.st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases: %v", err)
	}
	found := false
	for _, l := range leases {
		if l.ID == leaseID {
			found = true
		}
	}
	if !found {
		t.Fatal("interruptible lease on a runtime-incapable card was revoked — " +
			"preemption over an unrunnable card is wasted destruction")
	}
	if reason, _ := f.sched.WhyNotScheduled(id); reason != "runtime_mismatch" {
		t.Fatalf("why = %q, want runtime_mismatch", reason)
	}
}
