package scheduler_test

// issue_misadmission_test.go pins the 2026-12-17 watcher misadmission:
// requirements.tags that live on the DEVICE (the capability auto-tags
// arch:/runtime:/model: plus operator labels set via `jobd device config
// --tags`) but NOT on the host must still gate admission. The dynamic
// admission gate used to match tags against host labels ONLY, so a free,
// tag-matching card on a host whose labels miss the requirement was
// skipped wholesale and the job starved behind a no_fit refusal while the
// matching card sat unoccupied. hostDeviceTagsMatch now matches the
// host+device union (the same universe the static brief N filter reads),
// which is exactly what these tests assert.

import (
	"testing"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// newMisadFixture: one host h1 with labels that DELIBERATELY miss the
// requirement (host tags "linux" only), two cards carrying the CAPABILITY
// labels on the DEVICE ONLY — the 2026-12-17 production shape, where
// `jobd device config --tags` writes the plain operator labels
// (sm_86/sm_70, 3090/v100, cuda) onto the device rows and the probes
// merge in the arch:/runtime:/model: auto-tags on every re-probe:
//
//	h1:gpu0  NVIDIA GeForce RTX 3090  -> sm_86,3090,cuda (+arch:/runtime:/model:)
//	h1:gpu1  Tesla PG500-216          -> sm_70,v100,cuda (+arch:/runtime:/model:)
//
// So "sm_70"/"v100"/"cuda" exist on the device but not on the host.
func newMisadFixture(t *testing.T) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "NVIDIA GeForce RTX 3090", Runtime: "cuda",
				VRAMTotalMB: iptr(24576), VRAMFreeMB: iptr(23000)},
			{Key: "gpu1", Model: "Tesla PG500-216", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
		CPUCores:   16,
		MemTotalMB: 65536,
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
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
	// Host labels intentionally do NOT include sm_70 / v100 / cuda.
	if err := sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		Tags: []string{"linux"}, ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("RegisterHost(h1): %v", err)
	}
	// Steady production state: operator capability labels on the DEVICE
	// (jobd device config --tags) plus the probe auto-tags. The device
	// tag lists are the probe-merged set from RegisterHost above, so the
	// operator labels are unioned in exactly as `device config` stores
	// them, then a re-probe confirms auto-tag dedup (no duplicates).
	if err := st.UpdateDeviceConfig("h1:gpu0", 0,
		[]string{"sm_86", "3090", "cuda", "arch:sm_86", "runtime:cuda", "model:3090"}); err != nil {
		t.Fatalf("UpdateDeviceConfig(gpu0): %v", err)
	}
	if err := st.UpdateDeviceConfig("h1:gpu1", 0,
		[]string{"sm_70", "v100", "cuda", "arch:sm_70", "runtime:cuda", "model:v100"}); err != nil {
		t.Fatalf("UpdateDeviceConfig(gpu1): %v", err)
	}
	if err := sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		Tags: []string{"linux"}, ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("re-probe RegisterHost(h1): %v", err)
	}
	return &fixture{st: st, tp: tp, sched: sched}
}

func TestDeviceOnlyTagsAdmit(t *testing.T) {
	// Production shape of the 2026-12-17 misadmission: a V100 (PG500-216)
	// card free on socrates, host labels lacking sm_70/cuda, job req tags
	// ["sm_70","v100","cuda"] all present on the device. Pre-fix the host
	// gate skipped the whole host and the job sat queued no_fit behind a
	// free card; post-fix it is admitted to the tag-matching card.
	f := newMisadFixture(t)
	id := submitCap(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 8000,
		Tags: []string{"sm_70", "v100", "cuda"},
	})
	if !f.admit(t, nowUnix())[id] {
		w, _ := f.sched.WhyNotScheduled(id)
		d, _ := f.sched.WhyDetail(id)
		t.Fatalf("device-tag-only job refused on a fleet with a matching free card (why %q / %s)", w, d)
	}
	if got := admittedDevice(t, f, id); got != "h1:gpu1" {
		t.Fatalf("device-tag-only job placed on %s, want the tag-matching card h1:gpu1", got)
	}
}

func TestHostLabelsStillAdmit(t *testing.T) {
	// Regression guard for host-label-only requirements: a tag that lives
	// on the host (not the device) must still admit — the union gate
	// never drops the host side of the match universe.
	f := newMisadFixture(t)
	id := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 8000, Tags: []string{"linux"}})
	if !f.admit(t, nowUnix())[id] {
		w, _ := f.sched.WhyNotScheduled(id)
		d, _ := f.sched.WhyDetail(id)
		t.Fatalf("host-label job refused (why %q / %s)", w, d)
	}
}

func TestNoLabelNeverAdmits(t *testing.T) {
	// Guard against over-admission: a tag on NEITHER host nor device must
	// still refuse (the static brief N filter keeps marking it
	// unsatisfiable) and must NOT be placed anywhere.
	f := newMisadFixture(t)
	id := submitCap(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 8000,
		Tags: []string{"a100-here-never-matches"},
	})
	got := f.admit(t, nowUnix())
	if got[id] {
		t.Fatalf("job with a no-such tag was admitted (placed on %s) - over-admission",
			admittedDevice(t, f, id))
	}
}
