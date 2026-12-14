// e2e_watchdog_test.go extends TestE2EScenario (e2e_test.go, untouched —
// its helpers newRig/admit/poll/state are reused) with the brief-D
// watchdog + occupancy legs:
//
//   - deadline: a running job with deadline_s past its started_at is
//     TERM'd by PollOnce and settles to timed_out, with a store_decision
//     watchdog event recorded on the job.
//   - foreign occupancy: a device marked foreign-occupied refuses
//     admission with why-reason "foreign_work" until the job opts in via
//     requirements.allow_foreign.
//   - lease TTL: a lease acquired with expires_at in the past expires on
//     the next PollOnce sweep (devices freed).
package e2e_test

import (
	"testing"
	"time"

	"gpu-jobd/internal/store"
)

func TestE2EWatchdog(t *testing.T) {
	t.Run("deadline_watchdog", func(t *testing.T) {
		r := newRig(t)
		const t0 = 1_700_000_000

		id, err := r.st.CreateJob(store.Job{
			IdempotencyKey: "wd-deadline",
			Queue:          "gpu",
			Req:            store.Requirements{GPUs: 1, VRAMEachMB: 8000},
			Command:        []string{"bash", "-lc", "sleep 999"},
			EstDurationS:   iptr(10),
			DeadlineS:      iptr(2),
			State:          "queued",
			Submitter:      "wd-e2e",
			Priority:       "normal",
			QueuedAt:       t0,
			CreatedAt:      t0,
		})
		if err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		admit(t, r, t0)
		poll(t, r, t0) // launches: running with started_at = t0
		wantState(t, r, id, "running")

		// Within the deadline the job keeps running.
		poll(t, r, t0+1)
		wantState(t, r, id, "running")

		// Past the deadline: Fake Signal terminates the process, so the
		// same tick's poll observes death and settles it to timed_out.
		poll(t, r, t0+3)
		wantState(t, r, id, "timed_out")

		events, err := r.st.EventsFor("job", id)
		if err != nil {
			t.Fatalf("EventsFor: %v", err)
		}
		sawTerm, sawTimeout := false, false
		for _, e := range events {
			if e.Type != "store_decision" {
				continue
			}
			if e.Detail["action"] != "watchdog" {
				continue
			}
			switch e.Detail["step"] {
			case "term":
				sawTerm = true
			case "timed_out":
				sawTimeout = true
			}
		}
		if !sawTerm {
			t.Fatalf("no watchdog term event in %v", events)
		}
		if !sawTimeout {
			t.Fatalf("no watchdog timed_out event in %v", events)
		}
	})

	t.Run("foreign_occupancy_gate", func(t *testing.T) {
		r := newRig(t)
		const t0 = 1_700_000_000
		now := time.Now().UTC().Unix()

		// Both GPUs carry foreign compute per the probe.
		for _, ext := range []string{"h1:gpu0", "h1:gpu1"} {
			if err := r.st.MarkDeviceForeign(ext, true, "31337 python", now); err != nil {
				t.Fatalf("MarkDeviceForeign(%s): %v", ext, err)
			}
		}

		submit := func(key string, allow bool) int64 {
			t.Helper()
			// Since 2026-12-14 the unset policy default is 'fit' (brief R);
			// the refusal leg of this gate pins the explicit block opt-out.
			policy := ""
			if !allow {
				policy = "block"
			}
			id, err := r.st.CreateJob(store.Job{
				IdempotencyKey: key,
				Queue:          "foreign",
				Req:            store.Requirements{GPUs: 1, VRAMEachMB: 8000, AllowForeign: allow},
				Command:        []string{"bash", "-lc", "true"},
				EstDurationS:   iptr(10),
				State:          "queued",
				Submitter:      "wd-e2e",
				Priority:       "normal",
				QueuedAt:       t0,
				CreatedAt:      t0,
				ForeignPolicy:  policy,
			})
			if err != nil {
				t.Fatalf("CreateJob(%s): %v", key, err)
			}
			return id
		}

		// Without opt-in: admission refuses with the stable why reason.
		refused := submit("wd-foreign-refuse", false)
		if set := admit(t, r, t0); set[refused] {
			t.Fatalf("job %d admitted on foreign-occupied devices without allow_foreign", refused)
		}
		reason, err := r.sched.WhyNotScheduled(refused)
		if err != nil {
			t.Fatalf("WhyNotScheduled: %v", err)
		}
		if reason != "foreign_work" {
			t.Fatalf("why reason = %q, want %q", reason, "foreign_work")
		}

		// With opt-in: the same requirement shape admits.
		allowed := submit("wd-foreign-allow", true)
		if set := admit(t, r, t0); !set[allowed] {
			t.Fatalf("job %d not admitted despite allow_foreign (why=%v)", allowed,
				func() string { x, _ := r.sched.WhyNotScheduled(allowed); return x }())
		}
	})

	t.Run("lease_ttl_expiry", func(t *testing.T) {
		r := newRig(t)
		const t0 = 1_700_000_000

		leaseID, err := r.st.CreateLease(store.Lease{
			Holder:     "wd-ttl-holder",
			DeviceIDs:  []string{"h1:gpu0"},
			AcquiredAt: t0,
			State:      "held",
		})
		if err != nil {
			t.Fatalf("CreateLease: %v", err)
		}
		if err := r.st.SetLeaseExpiry(leaseID, t0+10); err != nil {
			t.Fatalf("SetLeaseExpiry: %v", err)
		}

		// Before the TTL the lease stays held and blocks via the
		// blocked_by_lease gate.
		poll(t, r, t0+5)
		leases, err := r.st.ActiveLeases()
		if err != nil {
			t.Fatalf("ActiveLeases: %v", err)
		}
		if len(leases) != 1 || leases[0].ID != leaseID {
			t.Fatalf("leases before TTL = %v, want the held lease", leases)
		}

		// Past the TTL the PollOnce sweep expires it.
		poll(t, r, t0+11)
		leases, err = r.st.ActiveLeases()
		if err != nil {
			t.Fatalf("ActiveLeases after TTL: %v", err)
		}
		for _, l := range leases {
			if l.ID == leaseID {
				t.Fatalf("lease %d still active after TTL sweep", leaseID)
			}
		}
		events, err := r.st.EventsFor("lease", leaseID)
		if err != nil {
			t.Fatalf("EventsFor(lease): %v", err)
		}
		sawExpiry := false
		for _, e := range events {
			if e.Type == "store_decision" && e.Detail["action"] == "lease_expired" {
				sawExpiry = true
			}
		}
		if !sawExpiry {
			t.Fatalf("no lease_expired store_decision event in %v", events)
		}
	})
}
