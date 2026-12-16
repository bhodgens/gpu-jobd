package transport

// Regression tests for the issue #94-class CUDA busy-host gap: while a
// sibling CUDA card is busy, the idle cards must still receive a
// non-nil empty ForeignPIDs slice (authoritative CLEAN). That clean
// verdict is what lets RegisterHost re-stamp last_probe_at and clear a
// stale occupied mark on the idle card, instead of the mark sticking
// (and the probe age ticking toward stale) until the WHOLE host is
// idle. CUDA per-card attribution is by authoritative gpu_uuid, so a
// card with no compute-app rows on a live query is genuinely idle.

import "testing"

// cudaBusyFixture: a two-card host where card0 (uuid ...aaaa) is busy
// with one attributed compute-app, and card1 (uuid ...bbbb) is idle.
const cudaBusyFixture = "0, Tesla V100-SXM2, 32768, 30000, GPU-aaaa\n1, Tesla V100-SXM2, 32768, 30000, GPU-bbbb\n"

// One attributed compute-app row on card0; card1 has no rows.
const cudaBusyAppsFixture = "GPU-aaaa, 4242, python3, 8192\n"

// A second compute-app row whose gpu_uuid is NOT among the probed
// cards: it must land in the catch-all, and its presence must SUPPRESS
// the idle-card clean fill (the process could be on any card we could
// not attribute).
const cudaBusyCatchAllAppsFixture = "GPU-aaaa, 4242, python3, 8192\nGPU-zzzz, 7777, ghost, 1024\n"

// The idle card (card1) must get a non-nil empty ForeignPIDs slice even
// while card0 is busy; card0 keeps its attributed process. This is the
// exact socrates:0/1 (idle) vs socrates:2 (busy) 2026-12-16 symptom.
func TestAssembleInventoryCudaBusyHostIdleCardClean(t *testing.T) {
	t.Parallel()
	inv, err := assembleInventory(buildProbeOut(
		cudaBusyFixture, cudaBusyAppsFixture, "", "", sysctlFixture))
	if err != nil {
		t.Fatalf("assembleInventory(cuda busy): unexpected error: %v", err)
	}
	busy, ok := deviceByKey(inv, "0")
	if !ok {
		t.Fatalf("device 0 missing from inventory %+v", inv.Devices)
	}
	if len(busy.ForeignPIDs) != 1 || busy.ForeignPIDs[0].PID != 4242 {
		t.Errorf("card0 ForeignPIDs = %v, want one process pid 4242", busy.ForeignPIDs)
	}
	idle, ok := deviceByKey(inv, "1")
	if !ok {
		t.Fatalf("device 1 missing from inventory %+v", inv.Devices)
	}
	if idle.ForeignPIDs == nil {
		t.Errorf("card1 ForeignPIDs = nil, want non-nil empty slice (authoritative clean on a live query, busy sibling)")
	} else if len(idle.ForeignPIDs) != 0 {
		t.Errorf("card1 ForeignPIDs = %v, want empty", idle.ForeignPIDs)
	}
	// No catch-all row -> nothing unattributed.
	if len(inv.HostForeign) != 0 {
		t.Errorf("HostForeign = %v, want empty when every row is attributed", inv.HostForeign)
	}
}

// When a compute-app row cannot be attributed to any probed card (its
// gpu_uuid is unknown), the idle card must NOT get a clean verdict:
// that catch-all process could be sitting on the idle card. Both
// cards stay nil = unknown, and the catch-all row surfaces host-wide.
func TestAssembleInventoryCudaBusyHostCatchAllStaysUnknown(t *testing.T) {
	t.Parallel()
	inv, err := assembleInventory(buildProbeOut(
		cudaBusyFixture, cudaBusyCatchAllAppsFixture, "", "", sysctlFixture))
	if err != nil {
		t.Fatalf("assembleInventory(cuda busy+catchall): unexpected error: %v", err)
	}
	if len(inv.HostForeign) != 1 || inv.HostForeign[0].PID != 7777 {
		t.Fatalf("HostForeign = %v, want one catch-all process pid 7777", inv.HostForeign)
	}
	for _, key := range []string{"0", "1"} {
		d, ok := deviceByKey(inv, key)
		if !ok {
			t.Fatalf("device %s missing", key)
		}
		// card0 has its attributed row; card1 must stay nil (unknown),
		// not a fabricated clean verdict while a catch-all process is
		// live somewhere on this host.
		if key == "0" {
			if len(d.ForeignPIDs) != 1 || d.ForeignPIDs[0].PID != 4242 {
				t.Errorf("card0 ForeignPIDs = %v, want one process pid 4242", d.ForeignPIDs)
			}
		} else if d.ForeignPIDs != nil {
			t.Errorf("card1 ForeignPIDs = %v, want nil (unknown: unattributed process may be on this card)", d.ForeignPIDs)
		}
	}
}
