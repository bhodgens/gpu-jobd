package scheduler

// tag_purge_test.go — issue #11 gate: on a model CHANGING re-probe
// (slot swapped hardware), operator tags that name the OLD card's
// capability are purged; on an unchanged model nothing is purged; on a
// free-form operator tag nothing is purged.

import (
	"reflect"
	"testing"

	"gpu-jobd/internal/store"
)

func purgeVia(stored []string, storedModel string, fresh store.Device, probeArch string) []string {
	return mergeAutoTags(stored, fresh, probeArch, storedModel != "" && storedModel != fresh.Model)
}

func TestModelSwapPurgesOldCapabilityTags(t *testing.T) {
	// borg incident: card0 was the R9700 (tags r9700+gfx1201 carried as
	// operator labels); post-reboot the slot probes as the 8060S iGPU
	// (gfx1151, probe-reported arch). Old capability tags must go.
	fresh := store.Device{
		Model:   "AMD Radeon 8060S Graphics",
		Runtime: "rocm",
	}
	got := purgeVia(
		[]string{"r9700", "gfx1201", "prod", "arch:gfx1201", "model:r9700"},
		"AMD Radeon AI PRO R9700", fresh, "gfx1151",
	)
	want := []string{"prod", "arch:gfx1151", "runtime:rocm", "model:strix"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tags after swap = %v, want %v (capability lies purged, free-form survives)", got, want)
	}
}

func TestUnchangedModelKeepsOperatorTags(t *testing.T) {
	// Normal re-probe (same model): every operator tag survives, autos refresh.
	fresh := store.Device{Model: "AMD Radeon AI PRO R9700", Runtime: "rocm"}
	got := purgeVia(
		[]string{"r9700", "prod", "gh87-ladder"},
		"AMD Radeon AI PRO R9700", fresh, "",
	)
	// model UNCHANGED => purge arm never fires; auto tags appended (model
	// slug + runtime; no probe arch, and no stored arch: tag in input).
	for _, want := range []string{"r9700", "prod", "gh87-ladder", "runtime:rocm", "model:r9700"} {
		found := false
		for _, g := range got {
			if g == want {
				found = true
			}
		}
		if !found {
			t.Errorf("unchanged-model re-probe lost operator tag %q: got %v", want, got)
		}
	}
}

func TestFirstProbeFreshSlotNoPurge(t *testing.T) {
	// storedModel == fresh.Model (same card re-probed, no model change):
	// the purge arm cannot fire — there is no hardware swap to be stale
	// about, and operator capability tags survive normal re-probes.
	fresh := store.Device{Model: "RTX 3090", Runtime: "cuda"}
	got := purgeVia([]string{"r9700"}, fresh.Model, fresh, "")
	found := false
	for _, g := range got {
		if g == "r9700" {
			found = true
		}
	}
	if !found {
		t.Fatalf("purge fired on an UNCHANGED model — operator tags must survive normal re-probes: %v", got)
	}
}

func TestUnknownModelDevicePurgesContradictingTags(t *testing.T) {
	// A device whose fresh model is UNKNOWN (derives no arch) is certainly
	// not the named card: capability tags purge, free-form survives.
	fresh := store.Device{Model: "Unknown Accelerator", Runtime: "rocm"}
	got := purgeVia(
		[]string{"v100", "sm_70", "keepme"},
		"Tesla PG500-216", fresh, "gfx1151",
	)
	for _, gone := range []string{"v100", "sm_70"} {
		for _, g := range got {
			if g == gone {
				t.Errorf("tag %q survived on an unknown-model device", gone)
			}
		}
	}
	found := false
	for _, g := range got {
		if g == "keepme" {
			found = true
		}
	}
	if !found {
		t.Errorf("free-form tag keepme was purged: %v", got)
	}
}
