package scheduler_test

// lease_activity_test.go covers brief T: idle-lease auto-expiry.
//
// A held lease must keep showing evidence of work — an explicit renew
// (TouchLease via the api RenewLease path), a running job on the broker
// whose device_ids intersect the lease, or real device usage at the
// latest probe (GPU VRAM draw-down past IdleVRAMMarginMB, host load1 past
// IdleLoad1 for cpu pools). Leases with no evidence older than
// Options.LeaseIdleS are expired ('expired' + audited store_decision
// {action:"lease_expired", reason:"idle"}); LeaseIdleS<=0 disables the
// sweep and the existing expires_at TTL keeps working alongside.
//
// Determinism: fixed clock ticks, no time.Now, no sleeps.

import (
	"testing"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

const cpuID = "h1:cpu" // the fixture host's cpu_pool device ext_id

// newIdleFixture builds the standard single-GPU rig (V100 gpu0: total
// 32768, free reported by the probe) with the brief-T lease-idle options
// applied on top of the committed fixture defaults.
func newIdleFixture(t *testing.T, idleS int, idleLoad1 float64) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda", VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(32700)},
		},
		CPUCores: 16,
	}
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
		LeaseIdleS:     idleS,
		IdleLoad1:      idleLoad1,
	})
	if err := sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22, Tags: []string{"rack1"},
		ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("RegisterHost(h1) error = %v", err)
	}
	return &fixture{st: st, tp: tp, sched: sched}
}

// leaseIdleDecision returns the idle-expiry store_decision detail on
// lease id, or nil when absent.
func leaseIdleDecision(t *testing.T, f *fixture, leaseID int64) map[string]any {
	t.Helper()
	events, err := f.st.EventsFor("lease", leaseID)
	if err != nil {
		t.Fatalf("EventsFor(lease,%d) error = %v", leaseID, err)
	}
	for _, e := range events {
		if e.Type == "store_decision" && e.Detail["action"] == "lease_expired" &&
			e.Detail["reason"] == "idle" {
			return e.Detail
		}
	}
	return nil
}

func leaseHeld(t *testing.T, f *fixture, leaseID int64) bool {
	t.Helper()
	leases, err := f.st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases error = %v", err)
	}
	for _, l := range leases {
		if l.ID == leaseID {
			return true
		}
	}
	return false
}

func getLease(t *testing.T, f *fixture, leaseID int64) store.Lease {
	t.Helper()
	leases, err := f.st.ListLeases("")
	if err != nil {
		t.Fatalf("ListLeases error = %v", err)
	}
	for _, l := range leases {
		if l.ID == leaseID {
			return l
		}
	}
	t.Fatalf("lease %d not found", leaseID)
	return store.Lease{}
}

func acquireLease(t *testing.T, f *fixture, devices []string, acquiredAt int64) int64 {
	t.Helper()
	id, err := f.st.CreateLease(store.Lease{
		Holder:     "idle-agent",
		DeviceIDs:  devices,
		AcquiredAt: acquiredAt,
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease error = %v", err)
	}
	return id
}

// ---------------------------------------------------------------- expiry

func TestLeaseIdleExpiry(t *testing.T) {
	t.Run("stale activity + idle device expires at the sweep", func(t *testing.T) {
		f := newIdleFixture(t, 600, 1.0)
		leaseID := acquireLease(t, f, []string{gpu0ID}, baseNow)
		// Probe already shows the card essentially free (32700 of 32768:
		// a 68 MB draw-down under the 256 MB margin = idle).
		f.poll(t, baseNow+599)
		if !leaseHeld(t, f, leaseID) {
			t.Fatal("lease expired 1s before the idle window")
		}
		f.poll(t, baseNow+601)
		if leaseHeld(t, f, leaseID) {
			t.Fatal("idle lease still held past LeaseIdleS")
		}
		d := leaseIdleDecision(t, f, leaseID)
		if d == nil {
			t.Fatal("no lease_expired reason=idle store_decision on the lease")
		}
		if d["lease"] != float64(leaseID) || d["idle_s"] != float64(601) {
			t.Fatalf("idle decision detail = %v, want lease=%d idle_s=601", d, leaseID)
		}
		// The state is 'expired' with a released stamp.
		if l := getLease(t, f, leaseID); l.State != "expired" || l.ReleasedAt == nil || *l.ReleasedAt != baseNow+601 {
			t.Fatalf("expired lease row = %+v, want state=expired released_at=tick", l)
		}
		// Freed device becomes admissible again.
		id := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})
		if admitted := f.admit(t, baseNow+602); !admitted[id] {
			t.Fatalf("job %d not admitted after idle lease expired", id)
		}
	})

	t.Run("TTL sweep still fires alongside the idle sweep", func(t *testing.T) {
		f := newIdleFixture(t, 600, 1.0)
		leaseID := acquireLease(t, f, []string{gpu0ID}, baseNow)
		if err := f.st.SetLeaseExpiry(leaseID, baseNow+10); err != nil {
			t.Fatalf("SetLeaseExpiry error = %v", err)
		}
		// TTL (10s) lands long before the idle window (600s).
		f.poll(t, baseNow+11)
		if leaseHeld(t, f, leaseID) {
			t.Fatal("TTL-breached lease still held")
		}
		if l := getLease(t, f, leaseID); l.State != "expired" {
			t.Fatalf("lease state = %q, want expired", l.State)
		}
		// The TTL decision carries no idle reason (distinct paths).
		events, _ := f.st.EventsFor("lease", leaseID)
		for _, e := range events {
			if e.Detail["action"] == "lease_expired" && e.Detail["reason"] == "idle" {
				t.Fatalf("TTL expiry mislabeled as idle: %+v", e.Detail)
			}
		}
	})
}

// ---------------------------------------------------------------- evidence

func TestLeaseActivityEvidence(t *testing.T) {
	t.Run("running job intersecting the lease keeps it alive", func(t *testing.T) {
		f := newIdleFixture(t, 600, 1.0)
		// Job first, then the lease on the same card: the broker's own
		// running job is activity for the external hold.
		jobID := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000})
		f.runToRunning(t, jobID, baseNow)
		leaseID := acquireLease(t, f, []string{gpu0ID}, baseNow)

		f.poll(t, baseNow+700) // past the idle window, but evidence exists
		if !leaseHeld(t, f, leaseID) {
			t.Fatal("lease expired despite a running job on its device")
		}
		if d := leaseIdleDecision(t, f, leaseID); d != nil {
			t.Fatalf("unexpected idle expiry decision: %v", d)
		}
		// The touch stamps activity at the tick (only when it changes).
		if l := getLease(t, f, leaseID); l.LastActivityAt == nil || *l.LastActivityAt != baseNow+700 {
			t.Fatalf("lease last_activity_at = %v, want %d", l.LastActivityAt, baseNow+700)
		}
	})

	t.Run("gpu vram draw-down past the margin counts as usage", func(t *testing.T) {
		f := newIdleFixture(t, 600, 1.0)
		leaseID := acquireLease(t, f, []string{gpu0ID}, baseNow)
		// Simulate the latest probe: 5 GB drawn down (free 27700 of 32768).
		used := iptr(27700)
		if err := f.st.SetDeviceProbe(gpu0ID, used, "", baseNow+650); err != nil {
			t.Fatalf("SetDeviceProbe error = %v", err)
		}
		f.poll(t, baseNow+700)
		if !leaseHeld(t, f, leaseID) {
			t.Fatal("lease expired while its device shows 5GB in use")
		}
		if l := getLease(t, f, leaseID); l.LastActivityAt == nil || *l.LastActivityAt != baseNow+700 {
			t.Fatalf("lease last_activity_at = %v, want %d", l.LastActivityAt, baseNow+700)
		}
	})

	t.Run("cpu_pool host load above threshold counts as usage", func(t *testing.T) {
		f := newIdleFixture(t, 600, 1.0)
		leaseID := acquireLease(t, f, []string{cpuID}, baseNow)
		// Host load1 lands from the probe path; 2.0 > IdleLoad1 1.0.
		if err := f.st.SetHostLoad("h1", 2.0, baseNow+650); err != nil {
			t.Fatalf("SetHostLoad error = %v", err)
		}
		f.poll(t, baseNow+700)
		if !leaseHeld(t, f, leaseID) {
			t.Fatal("cpu lease expired while host load1 is above the idle threshold")
		}
		// Load drops back to idle: next window expires the lease.
		if err := f.st.SetHostLoad("h1", 0.5, baseNow+701); err != nil {
			t.Fatalf("SetHostLoad error = %v", err)
		}
		f.poll(t, baseNow+1302) // last activity baseNow+700, idle 602 > 600
		if leaseHeld(t, f, leaseID) {
			t.Fatal("cpu lease survived after load evidence disappeared")
		}
	})

	t.Run("renew resets the idle clock", func(t *testing.T) {
		f := newIdleFixture(t, 600, 1.0)
		leaseID := acquireLease(t, f, []string{gpu0ID}, baseNow)
		// Renew (api RenewLease -> TouchLease) at the halfway mark.
		if err := f.st.TouchLease(leaseID, baseNow+500); err != nil {
			t.Fatalf("TouchLease error = %v", err)
		}
		f.poll(t, baseNow+601) // >600 since acquire, but only 101 since renew
		if !leaseHeld(t, f, leaseID) {
			t.Fatal("lease expired although it was renewed 101s earlier")
		}
		f.poll(t, baseNow+1101) // 601s after the renew stamp -> expired
		if leaseHeld(t, f, leaseID) {
			t.Fatal("lease survived expiry a full idle window after its renew")
		}
	})
}

// ---------------------------------------------------------------- disable

func TestLeaseIdleDisabled(t *testing.T) {
	f := newIdleFixture(t, 0, 1.0) // LeaseIdleS=0 -> sweep disabled
	leaseID := acquireLease(t, f, []string{gpu0ID}, baseNow)
	f.poll(t, baseNow+100000)
	if !leaseHeld(t, f, leaseID) {
		t.Fatal("idle sweep fired although LeaseIdleS=0 (disabled)")
	}
	// A zero-value Options elsewhere keeps the historical never-expire
	// semantics: the committed fixture runs with no LeaseIdleS set, and
	// TestWatchdogLeaseTTL proves only the TTL path fires there.
}
