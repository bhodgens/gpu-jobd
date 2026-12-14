package scheduler_test

// Wave-3 brief C scheduler tests (new file only — committed gate files
// untouched): foreign occupancy -> admission refusal (+ AllowForeign opt-in
// + pid-summary detail), probe_result / fence_cleared event emission,
// expired-fence non-blocking, RegisterHost occupancy persistence, and
// PollOnce per-job poll-error continuation.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// ---------------------------------------------------------------- occupancy -> store

func TestRegisterHostPersistsForeignOccupancy(t *testing.T) {
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(4000),
				ForeignPIDs: []transport.ForeignProcess{{PID: 4123, Name: "test-kvq-fidelity", VRAMMB: 28100}}},
			{Key: "gpu1", Model: "RTX 3060", Runtime: "cuda",
				VRAMTotalMB: iptr(12288), VRAMFreeMB: iptr(11000)},
		},
	}
	f := newFixtureWith(t, inv)

	devices, err := f.st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices error = %v", err)
	}
	var g0, g1 store.Device
	for _, d := range devices {
		switch d.DeviceKey {
		case "gpu0":
			g0 = d
		case "gpu1":
			g1 = d
		}
	}
	if !g0.ForeignOccupied {
		t.Fatal("gpu0 ForeignOccupied = false after probed foreign pid, want true")
	}
	if g0.LastSeenPidSummary != "pid 4123 test-kvq-fidelity 28100MB" {
		t.Fatalf("gpu0 pid summary = %q, want the compact foreign pid line", g0.LastSeenPidSummary)
	}
	if g1.ForeignOccupied {
		t.Fatal("gpu1 ForeignOccupied = true with no foreign pids, want false")
	}

	// probe_result event emitted on the host entity with {devices, foreign}.
	host, err := f.st.GetHost("h1")
	if err != nil || host == nil {
		t.Fatalf("GetHost(h1) = (%v, %v)", host, err)
	}
	events, err := f.st.EventsFor("host", host.ID)
	if err != nil {
		t.Fatalf("EventsFor(host) error = %v", err)
	}
	sawProbe := false
	for _, e := range events {
		if e.Type == "probe_result" {
			sawProbe = true
			if e.Detail["devices"] == nil {
				t.Fatalf("probe_result detail lacks devices: %v", e.Detail)
			}
			if e.Detail["foreign"] == nil {
				t.Fatalf("probe_result detail lacks foreign: %v", e.Detail)
			}
		}
	}
	if !sawProbe {
		t.Fatalf("no probe_result event on host after RegisterHost (events: %+v)", events)
	}
}

// ---------------------------------------------------------------- admission gate

// submitForeign is submit-with-requirements for the allow_foreign axis.
// The no-allow row pins ForeignPolicy explicitly: since 2026-12-14 the
// unset default is 'fit', so the block refusal this test pins only holds
// as an explicit opt-out (brief R).
func submitForeign(t *testing.T, f *fixture, allow bool) int64 {
	t.Helper()
	f.seq++
	policy := ""
	if !allow {
		policy = "block"
	}
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: fmt.Sprintf("fx-%d", f.seq),
		Queue:          "gpu",
		Req: store.Requirements{
			GPUs:         1,
			VRAMEachMB:   10000,
			AllowForeign: allow,
		},
		Command:       []string{"sleep", "60"},
		Submitter:     "test",
		Priority:      "normal",
		State:         "queued",
		ForeignPolicy: policy,
	})
	if err != nil {
		t.Fatalf("CreateJob error = %v", err)
	}
	return id
}

func TestForeignOccupancyBlocksAdmission(t *testing.T) {
	// Single GPU carrying a foreign process.
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000),
				ForeignPIDs: []transport.ForeignProcess{{PID: 4123, Name: "stranger", VRAMMB: 28100}}},
		},
	}
	f := newFixtureWith(t, inv)

	id := submitForeign(t, f, false)
	if admitted := f.admit(t, baseNow); admitted[id] {
		t.Fatal("job admitted onto a foreign-occupied device without allow_foreign")
	}
	// Why: the reason plus a detail line carrying the REAL pid summary.
	got, err := f.sched.WhyNotScheduled(id)
	if err != nil {
		t.Fatalf("WhyNotScheduled error = %v", err)
	}
	if got != "foreign_work" {
		t.Fatalf("WhyNotScheduled = %q, want %q", got, "foreign_work")
	}
	detail, err := f.sched.WhyDetail(id)
	if err != nil {
		t.Fatalf("WhyDetail error = %v", err)
	}
	if !containsStr(detail, "pid 4123 stranger 28100MB") {
		t.Fatalf("WhyDetail = %q, want it to render the foreign pid summary", detail)
	}

	// A second, allow_foreign job on the same fleet IS admissible.
	f2 := newFixtureWith(t, inv)
	id2 := submitForeign(t, f2, true)
	if admitted := f2.admit(t, baseNow); !admitted[id2] {
		t.Fatal("allow_foreign job not admitted onto foreign-occupied device")
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- fence expiry via tick

func TestPollOnceExpiresFences(t *testing.T) {
	f := newFixtureOneGPU(t)

	fenceID, err := f.st.SetFence(store.Fence{
		DeviceIDs: []string{gpu0ID},
		Reason:    "brief maintenance",
		Actor:     "ops",
		CreatedAt: iptr(baseNow),
		Until:     iptr(baseNow + 5),
	})
	if err != nil {
		t.Fatalf("SetFence error = %v", err)
	}

	// Blocked before expiry.
	id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})
	if admitted := f.admit(t, baseNow); admitted[id] {
		t.Fatal("job admitted onto a fenced device")
	}

	// The tick past `until` auto-clears the fence with a fence_cleared event.
	f.poll(t, baseNow+10)

	active, err := f.st.ActiveFences()
	if err != nil {
		t.Fatalf("ActiveFences error = %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("ActiveFences len = %d after expiry tick, want 0", len(active))
	}
	events, err := f.st.EventsFor("fence", fenceID)
	if err != nil {
		t.Fatalf("EventsFor(fence) error = %v", err)
	}
	sawCleared := false
	for _, e := range events {
		if e.Type == "fence_cleared" {
			sawCleared = true
		}
	}
	if !sawCleared {
		t.Fatalf("no fence_cleared event from the expiry sweep (events: %+v)", events)
	}

	// Freed device becomes admissible.
	if admitted := f.admit(t, baseNow+10); !admitted[id] {
		t.Fatal("job not admitted after fence expiry sweep")
	}
}

func TestExpiredFenceDoesNotBlockBeforeSweep(t *testing.T) {
	// Belt-and-braces: even with no PollOnce tick run yet, a fence whose
	// until is past now must not block admission at that now.
	f := newFixtureOneGPU(t)
	if _, err := f.st.SetFence(store.Fence{
		DeviceIDs: []string{gpu0ID},
		Reason:    "window",
		Actor:     "ops",
		CreatedAt: iptr(baseNow),
		Until:     iptr(baseNow + 5),
	}); err != nil {
		t.Fatalf("SetFence error = %v", err)
	}
	id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})
	if admitted := f.admit(t, baseNow+100); !admitted[id] {
		t.Fatal("expired (until < now) fence still blocked admission without a sweep tick")
	}
}

// ---------------------------------------------------------------- max_concurrent survival

func TestReprobePreservesMaxConcurrent(t *testing.T) {
	f := newFixture(t)
	if err := f.st.UpdateDeviceConfig(gpu0ID, 3, nil); err != nil {
		t.Fatalf("UpdateDeviceConfig error = %v", err)
	}
	// ServeLoop's probe tick re-registers the host; the scripted inventory
	// carries no max_concurrent, so the stored 3 must survive.
	if err := f.sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		Tags: []string{"rack1"}, ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("re-RegisterHost error = %v", err)
	}
	devices, _ := f.st.ListDevices()
	for _, d := range devices {
		if d.ExtID == gpu0ID && d.MaxConcurrent != 3 {
			t.Fatalf("MaxConcurrent = %d after re-probe, want 3", d.MaxConcurrent)
		}
	}
}

// ---------------------------------------------------------------- poll abort (finding 7)

// flakyTransport fails Poll for one named host (a dead host over SSH) while
// passing everything else through.
type flakyTransport struct {
	transport.Transport
	pollFailHost string
}

func (t flakyTransport) Poll(ctx context.Context, h transport.HostRef, pid int, donePath string) (transport.JobRuntime, error) {
	if h.Name == t.pollFailHost {
		return transport.JobRuntime{}, errors.New("ssh: host down")
	}
	return t.Transport.Poll(ctx, h, pid, donePath)
}

func TestPollOnceContinuesPastPollError(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tp := transport.NewFake()
	oneGPU := func() transport.DeviceInventory {
		return transport.DeviceInventory{
			Devices: []transport.DeviceReport{
				{Key: "gpu0", Model: "V100", Runtime: "cuda", VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
			},
		}
	}
	tp.SetProbe("h1", oneGPU(), nil)
	tp.SetProbe("h2", oneGPU(), nil)

	sched := scheduler.New(st, flakyTransport{Transport: tp, pollFailHost: "h2"}, scheduler.Options{
		ProbeIntervalS: 60, PollIntervalS: 1, GraceTermS: 1, Backfill: true,
	})
	for _, name := range []string{"h1", "h2"} {
		if err := sched.RegisterHost(store.Host{
			Name: name, SSHTarget: "agent@" + name, SSHPort: 22, State: "up", ProbeIntervalS: 60,
		}); err != nil {
			t.Fatalf("RegisterHost(%s) error = %v", name, err)
		}
	}

	// One job pinned to each host, both driven to running.
	pinned := func(host string, seq int) int64 {
		t.Helper()
		id, err := st.CreateJob(store.Job{
			IdempotencyKey: fmt.Sprintf("flaky-%d", seq),
			Queue:          "gpu",
			Req:            store.Requirements{GPUs: 1, VRAMEachMB: 10000, HostPin: host},
			Command:        []string{"sleep", "60"},
			Submitter:      "test",
			Priority:       "normal",
			State:          "queued",
			QueuedAt:       baseNow + int64(seq),
			CreatedAt:      baseNow,
		})
		if err != nil {
			t.Fatalf("CreateJob(%s) error = %v", host, err)
		}
		return id
	}
	j1 := pinned("h1", 1) // healthy host, job will Finish
	j2 := pinned("h2", 2) // dead host, poll errors

	ctx := context.Background()
	ids, err := sched.AdmitOnce(ctx, baseNow)
	if err != nil {
		t.Fatalf("AdmitOnce error = %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("admitted %d jobs, want 2", len(ids))
	}
	if err := sched.PollOnce(ctx, baseNow); err != nil {
		t.Fatalf("launch PollOnce error = %v", err)
	}

	// Finish j1's process, leave j2's alone.
	j1row, _ := st.GetJob(j1)
	j2row, _ := st.GetJob(j2)
	if j1row.RemotePID == nil || j2row.RemotePID == nil {
		t.Fatal("jobs missing pid after launch")
	}
	tp.Finish(*j1row.RemotePID, 0)

	// One host's Poll fails; the tick must NOT abort: j1 still settles done.
	if err := sched.PollOnce(ctx, baseNow+10); err != nil {
		t.Fatalf("PollOnce with a dead host error = %v, want nil (other jobs must advance)", err)
	}
	if j, _ := st.GetJob(j1); j.State != "done" {
		t.Fatalf("j1 state = %q, want done despite host h2 poll failure", j.State)
	}
	if j, _ := st.GetJob(j2); j.State != "running" {
		t.Fatalf("j2 state = %q, want still running (its host was unreachable)", j.State)
	}
}
