package scheduler_test

// occupancy_unknown_test.go — issue #9 follow-up / migration 009 gates.
// The device occupancy verdict is TRI-STATE (occupied / known-clean /
// unknown) and unknown must be persisted so it survives restarts:
//
//   - an UNKNOWN-verdict probe still advances last_probe_at (freshness
//     truthful) but sets occupancy_unknown=1;
//   - the #6 idle-ceiling classifier and the #7 usable-ceiling gate
//     abstain on occupancy_unknown=1 cards (a hung tool's reading can
//     bound nothing);
//   - a subsequent KNOWN verdict flips the flag back.

import (
	"context"
	"strings"
	"testing"
	"time"

	"gpu-jobd/internal/store"
)

func nowUnixT() int64 { return time.Now().UTC().Unix() }

func TestUnknownVerdictStampsAgeAndSetsFlag(t *testing.T) {
	f := newIdleProbedFixture(t)
	devs, err := f.st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	var ext string
	for _, d := range devs {
		if d.Kind == "gpu" {
			ext = d.ExtID
			break
		}
	}
	if ext == "" {
		t.Fatal("no gpu device in fixture")
	}

	// Simulate the scheduler's unknown-verdict stamp (hung GPU tool).
	now := nowUnixT()
	if err := f.st.SetDeviceProbeUnknown(ext, now); err != nil {
		t.Fatalf("SetDeviceProbeUnknown: %v", err)
	}
	got, err := f.st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	for _, d := range got {
		if d.ExtID == ext {
			if !d.OccupancyUnknown {
				t.Fatalf("OccupancyUnknown = false after unknown stamp, want true")
			}
			if d.LastProbeAt == nil || now-*d.LastProbeAt > 2 {
				t.Fatalf("LastProbeAt = %v, want ~%d (age must advance on unknown)", d.LastProbeAt, now)
			}
		}
	}

	// A subsequent KNOWN verdict flips the flag back.
	if err := f.st.SetDeviceProbe(ext, iptr(11000), "", nowUnixT()); err != nil {
		t.Fatalf("SetDeviceProbe: %v", err)
	}
	got, _ = f.st.ListDevices()
	for _, d := range got {
		if d.ExtID == ext && d.OccupancyUnknown {
			t.Fatalf("OccupancyUnknown still true after known verdict")
		}
	}
}

func TestIdleCeilingAbstainsOnPersistedUnknown(t *testing.T) {
	// Issue #9 incident shape, persisted: borg's --showpids hung, so the
	// card carries occupancy_unknown=1. The #6 classifier must treat it
	// as a dynamic candidate (no unsatisfiable refusal) even though its
	// stale free reading is below the demand — the verdict is UNKNOWN,
	// not authoritative-idle-short.
	f := newIdleProbedFixture(t)
	now := nowUnixT()
	got, _ := f.st.ListDevices()
	for _, d := range got {
		if strings_hasSuffix(d.ExtID, "gpu1") { // the 12288-total 3060, 11000 free
			if err := f.st.SetDeviceProbeUnknown(d.ExtID, now); err != nil {
				t.Fatalf("SetDeviceProbeUnknown: %v", err)
			}
		}
	}
	head := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 12000, Tags: []string{"model:3060"},
	}, iptr(3600))
	f.admit(t, now)
	if w := f.why(t, head); w == "unsatisfiable" {
		t.Fatal("idle-ceiling fired on an occupancy_unknown card — unknown must abstain, not classify")
	}
}

func TestUsableCeilingAbstainsOnPersistedUnknown(t *testing.T) {
	// The #7 gate mirror: an all-unknown fleet must abstain (known=false)
	// so submits pass through to the scheduler instead of getting a 400
	// built from a reading that cannot bound anything.
	f := newIdleProbedFixture(t)
	now := nowUnixT()
	got, _ := f.st.ListDevices()
	for _, d := range got {
		if d.Kind == "gpu" {
			if err := f.st.SetDeviceProbeUnknown(d.ExtID, now); err != nil {
				t.Fatalf("SetDeviceProbeUnknown: %v", err)
			}
		}
	}
	if _, _, known := f.sched.UsableVRAMCeiling(store.Requirements{GPUs: 1, VRAMEachMB: 40000}); known {
		t.Fatal("usable ceiling known on an all-unknown fleet — must abstain")
	}
}

func TestProbeVerdictFlipsFlagOnRealAnswer(t *testing.T) {
	// End-to-end through RegisterHost: unknown after a hung tool (sentinel
	// section), then a real probe answer clears the flag and stamps fresh
	// VRAM.
	f := newIdleProbedFixture(t)
	now := nowUnixT()
	got, _ := f.st.ListDevices()
	var ext string
	for _, d := range got {
		if d.Kind == "gpu" {
			ext = d.ExtID
			if err := f.st.SetDeviceProbeUnknown(d.ExtID, now); err != nil {
				t.Fatalf("SetDeviceProbeUnknown: %v", err)
			}
		}
	}
	// A clean full probe on h1 (the fixture transport still answers).
	if err := f.sched.RegisterHostCtx(context.Background(), store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("RegisterHostCtx: %v", err)
	}
	got, _ = f.st.ListDevices()
	for _, d := range got {
		if d.ExtID == ext {
			if d.OccupancyUnknown {
				t.Fatal("OccupancyUnknown still set after a known-verdict probe")
			}
			if d.VRAMFreeMB == nil {
				t.Fatal("VRAMFreeMB nil after known-verdict probe")
			}
		}
	}
}

// helpers kept local to avoid churning shared fixtures
func strings_hasSuffix(s, suf string) bool {
	return len(s) >= len(suf) && s[len(s)-len(suf):] == suf
}

var _ = strings.HasPrefix
