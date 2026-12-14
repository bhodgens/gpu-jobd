package scheduler_test

// issue94_test.go covers the brief-E admission hardening (new file only —
// committed gate files untouched):
//   - occupied + FRESH probe data  -> reason "foreign_work" (unchanged),
//   - occupied + STALE (age > StaleProbeS) -> reason "probe_stale" with
//     the age + pid summary in the why detail (still refused, fail-safe),
//   - allow_foreign bypasses both,
//   - RegisterHost stamps device.last_probe_at on probe success and marks
//     devices stale on probe failure (host's occupancy data suspect),
//   - probe_stale behaves like foreign_work for backfill (does not
//     suppress it).

import (
	"errors"
	"strings"
	"testing"
	"time"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// nowUnix is the wall clock the fixtures' RegisterHost stamps probe ages
// against (RegisterHost uses time.Now internally; admission ticks are
// driven as nowUnix()+age).
func nowUnix() int64 { return time.Now().UTC().Unix() }

// staleReasonOK accepts probe_stale as a stable reason alongside the
// committed gate's set (gate helper is test-local; extending it here for
// the new file's own assertions).
func staleReasonOK(reason string) bool {
	return reason == "probe_stale" || stableReason(reason) || reason == "foreign_work"
}

func newStaleFixture(t *testing.T, opts scheduler.Options) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000),
				ForeignPIDs: []transport.ForeignProcess{{PID: 4123, Name: "stranger", VRAMMB: 28100}}},
		},
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:) error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tp := transport.NewFake()
	tp.SetProbe("h1", inv, nil)
	if opts.StaleProbeS == 0 {
		opts.StaleProbeS = 300
	}
	if opts.ProbeIntervalS <= 0 {
		opts.ProbeIntervalS = 60
	}
	if opts.PollIntervalS <= 0 {
		opts.PollIntervalS = 1
	}
	if opts.GraceTermS <= 0 {
		opts.GraceTermS = 1
	}
	sched := scheduler.New(st, tp, opts)
	if err := sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		Tags: []string{"rack1"}, ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("RegisterHost(h1) error = %v", err)
	}
	return &fixture{st: st, tp: tp, sched: sched}
}

// submitStale is submit-with-requirements for the freshness axis. The
// non-allow rows pin ForeignPolicy=block explicitly: since 2026-12-14 the
// unset default is 'fit' (brief R), and this file tests the fail-safe
// refusal semantics that block (and fit-on-stale) guarantee.
func submitStale(t *testing.T, f *fixture, allow bool) int64 {
	t.Helper()
	f.seq++
	policy := ""
	if !allow {
		policy = "block"
	}
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: "i94-" + string(rune('a'+f.seq)),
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

// ---------------------------------------------------------------- reason split

func TestProbeStaleAdmissionRule(t *testing.T) {
	tests := []struct {
		name     string
		probeAge int64 // seconds between RegisterHost stamp and admit tick
		want     string
	}{
		{name: "fresh occupancy -> foreign_work", probeAge: 60, want: "foreign_work"},
		{name: "within threshold stays foreign_work", probeAge: 280, want: "foreign_work"},
		{name: "600s old -> probe_stale", probeAge: 600, want: "probe_stale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newStaleFixture(t, scheduler.Options{StaleProbeS: 300})
			id := submitStale(t, f, false)

			// RegisterHost stamps last_probe_at with wall time; drive the
			// admission tick far enough past it to reach the desired age.
			now := nowUnix() + tt.probeAge
			if admitted := f.admit(t, now); admitted[id] {
				t.Fatalf("job %d admitted onto foreign-occupied device; want fail-safe refusal", id)
			}
			got, err := f.sched.WhyNotScheduled(id)
			if err != nil {
				t.Fatalf("WhyNotScheduled error = %v", err)
			}
			if !staleReasonOK(got) {
				t.Fatalf("why = %q, want a stable reason", got)
			}
			if got != tt.want {
				t.Fatalf("why = %q, want %q", got, tt.want)
			}
			detail, err := f.sched.WhyDetail(id)
			if err != nil {
				t.Fatalf("WhyDetail error = %v", err)
			}
			// Real probe data in both branches; age text in the stale one.
			if !containsStr(detail, "pid 4123 stranger 28100MB") {
				t.Fatalf("why detail %q lacks the foreign pid summary", detail)
			}
			if tt.want == "probe_stale" {
				if !containsStr(detail, "occupancy may be cleared") {
					t.Fatalf("why detail %q lacks the stale-occupancy warning", detail)
				}
			}
		})
	}
}

// TestProbeStaleNeverStamped: a foreign mark carried with NO probe stamp
// (legacy row) refuses as probe_stale — the age text says so instead of
// claiming a bogus number.
func TestProbeStaleNeverStamped(t *testing.T) {
	f := newFixtureOneGPU(t)
	host, err := f.st.GetHost("h1")
	if err != nil || host == nil {
		t.Fatalf("GetHost(h1) = (%v, %v)", host, err)
	}
	// Re-seed the card as a legacy row: foreign verdict, no probe stamp,
	// state unknown (UpsertDevice COALESCE keeps the NULL last_probe_at).
	d := mkStaleDevice(host.ID, "gpu0")
	if _, err := f.st.UpsertDevice(d); err != nil {
		t.Fatalf("UpsertDevice error = %v", err)
	}
	id := submitStale(t, f, false)
	if admitted := f.admit(t, baseNow); admitted[id] {
		t.Fatal("job admitted onto foreign device with unknown-state data")
	}
	got, _ := f.sched.WhyNotScheduled(id)
	if got != "probe_stale" {
		t.Fatalf("why = %q, want probe_stale (state != ok cannot back a foreign_work verdict)", got)
	}
	detail, _ := f.sched.WhyDetail(id)
	if !strings.Contains(detail, "no successful probe timestamp") {
		t.Fatalf("why detail %q should report the missing probe stamp", detail)
	}
}

// TestAllowForeignBypassesStale: allow_foreign admits onto stale-occupied
// cards too — the bypass covers both refusal flavors.
func TestAllowForeignBypassesStale(t *testing.T) {
	f := newStaleFixture(t, scheduler.Options{StaleProbeS: 300})
	id := submitStale(t, f, true)
	now := nowUnix() + 5000 // deeply stale
	if admitted := f.admit(t, now); !admitted[id] {
		t.Fatal("allow_foreign job not admitted onto stale-occupied device")
	}
}

// ---------------------------------------------------------------- probe lifecycle

func TestRegisterHostStampsAndStalesDevices(t *testing.T) {
	f := newStaleFixture(t, scheduler.Options{StaleProbeS: 300})

	devices, err := f.st.ListDevices()
	if err != nil || len(devices) == 0 {
		t.Fatalf("ListDevices = (%v, %v)", devices, err)
	}
	for _, d := range devices {
		if d.Kind != "gpu" {
			continue
		}
		if d.LastProbeAt == nil {
			t.Fatalf("device %s LastProbeAt nil after successful RegisterHost probe", d.ExtID)
		}
		if d.State != "ok" {
			t.Fatalf("device %s state = %q after probe success, want ok", d.ExtID, d.State)
		}
	}

	// Now break the probe: re-RegisterHost must mark the devices stale so
	// admission stops trusting the occupancy verdicts.
	f.tp.SetProbe("h1", transport.DeviceInventory{}, errors.New("ssh: probe failed"))
	if err := f.sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		Tags: []string{"rack1"}, ProbeIntervalS: 60, State: "up",
	}); err == nil {
		t.Fatal("RegisterHost with failing probe error = nil, want probe error")
	}
	devices, _ = f.st.ListDevices()
	for _, d := range devices {
		if d.State != "stale" {
			t.Fatalf("device %s state = %q after probe failure, want stale", d.ExtID, d.State)
		}
	}

	// A GPU-need job must NOT falsely claim foreign_work on stale data.
	// With the host itself unreachable the fleet view is empty, so the
	// chosen string is no_fit (never a stale foreign_work claim); when
	// the host is up but the verdicts are stale it is probe_stale (the
	// sibling table test above pins that branch).
	id := submitStale(t, f, false)
	if admitted := f.admit(t, nowUnix()+10_000); admitted[id] {
		t.Fatal("job admitted while the only candidate's probe data is stale")
	}
	got, _ := f.sched.WhyNotScheduled(id)
	if got == "foreign_work" {
		t.Fatalf("why = %q, want no_fit/probe_stale, not a stale foreign_work claim", got)
	}
	if got != "no_fit" {
		t.Fatalf("why = %q, want no_fit (host unreachable: no up candidates)", got)
	}
}

// ---------------------------------------------------------------- backfill parity

func TestProbeStaleDoesNotSuppressBackfill(t *testing.T) {
	// Two cards: gpu0 foreign-occupied (verdict ages past StaleProbeS),
	// gpu1 free but small. The head (10GB) is refused probe_stale; like
	// foreign_work it must NOT hold the line, so a LONG backfill job
	// (est beyond the head's, which a capacity blocker would reject)
	// still admits onto gpu1.
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000),
				ForeignPIDs: []transport.ForeignProcess{{PID: 4123, Name: "stranger", VRAMMB: 28100}}},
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

	head := f.submit(t, jobSpec{gpus: 1, vramEachMB: 10000, estS: iptr(3600)})  // only fits gpu0
	behind := f.submit(t, jobSpec{gpus: 1, vramEachMB: 4000, estS: iptr(7200)}) // fits gpu1, longer than head

	admitted := f.admit(t, nowUnix()+5000) // stale territory
	if admitted[head] {
		t.Fatal("head job admitted onto stale-occupied device")
	}
	if r, _ := sched.WhyNotScheduled(head); r != "probe_stale" {
		t.Fatalf("head why = %q, want probe_stale", r)
	}
	if !admitted[behind] {
		w, _ := sched.WhyNotScheduled(behind)
		t.Fatalf("backfill job %d not admitted (why %q); probe_stale must not suppress backfill like foreign_work", behind, w)
	}
}

func mkStaleDevice(hostID int64, key string) store.Device {
	return store.Device{
		HostID:             hostID,
		DeviceKey:          key,
		Kind:               "gpu",
		Model:              "V100",
		Runtime:            "cuda",
		VRAMTotalMB:        iptr(32768),
		VRAMFreeMB:         iptr(30000),
		MaxConcurrent:      1,
		State:              "unknown",
		ForeignOccupied:    true,
		LastSeenPidSummary: "pid 9 legacy",
	}
}
