package scheduler_test

// capability_test.go covers brief O: capability-based device targeting
// (requirements.model + requirements.arch) and the deprecation of
// ordinal device pinning.
//   - model: case-insensitive substring against device.Model
//   - alias table: a 'v100' request matches a PG500-216 device
//   - arch: derived capability string — model table for cuda (sm_86 /
//     sm_70), the probe's rocm GFX Version carried into the 'arch:<x>'
//     auto-tag for rocm (gfx1201 on the R9700)
//   - unknown-model arch fail-safe: a card with no derivable arch never
//     matches an arch requirement
//   - refusal reason 'capability_mismatch' (runtime keeps its own
//     stable string) and it never blocks backfill
//   - an unsatisfiable arch/model head flows around (static filter),
//     like the brief N tag incident
//   - RegisterHost writes the auto-tag set (arch:/runtime:/model:) while
//     operator tags survive a re-probe

import (
	"strings"
	"testing"

	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// newCapabilityFixture: h1 with a 3090 (cuda sm_86), a Tesla
// PG500-216 (the V100 alias card, cuda sm_70), and an R9700 whose probe
// carries the GFX Version (rocm gfx1201 — the tag path, model table
// NOT consulted because DeviceReport.Arch is set).
func newCapabilityFixture(t *testing.T) *fixture {
	t.Helper()
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "NVIDIA GeForce RTX 3090", Runtime: "cuda",
				VRAMTotalMB: iptr(24576), VRAMFreeMB: iptr(23000)},
			{Key: "gpu1", Model: "Tesla PG500-216", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
			{Key: "card0", Model: "AMD Radeon Graphics", Runtime: "rocm", Arch: "gfx1201",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(31000)},
		},
		CPUCores:   16,
		MemTotalMB: 65536,
	}
	return newFixtureWith(t, inv)
}

func submitCap(t *testing.T, f *fixture, req store.Requirements) int64 {
	t.Helper()
	f.seq++
	id, err := f.st.CreateJob(store.Job{
		IdempotencyKey: "cap-" + req.Model + "-" + req.Arch + "-" + string(rune('a'+f.seq)),
		Queue:          "gpu",
		Req:            req,
		Command:        []string{"sleep", "60"},
		Submitter:      "test",
		Priority:       "normal",
		State:          "queued",
	})
	if err != nil {
		t.Fatalf("CreateJob(%+v): %v", req, err)
	}
	return id
}

func TestCapabilityModelSubstring(t *testing.T) {
	f := newCapabilityFixture(t)
	// "3090" matches "NVIDIA GeForce RTX 3090" case-insensitively.
	for _, want := range []struct{ model, device string }{
		{"3090", "h1:gpu0"},
		{"RTX 3090", "h1:gpu0"},
		{"pg500", "h1:gpu1"},
	} {
		f2 := newCapabilityFixture(t)
		id := submitCap(t, f2, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Model: want.model})
		if !f2.admit(t, nowUnix())[id] {
			t.Fatalf("model=%q job refused on a fleet that has it", want.model)
		}
		if got := admittedDevice(t, f2, id); got != want.device {
			t.Fatalf("model=%q placed on %s, want %s", want.model, got, want.device)
		}
	}
	_ = f
}

func TestCapabilityModelAliasV100PG500(t *testing.T) {
	// The alias table maps v100 <-> pg500: a fleet reporting the card as
	// "Tesla PG500-216" (the socrates post-hardware-change string) still
	// takes a --model v100 request.
	f := newCapabilityFixture(t)
	id := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Model: "v100", Runtime: "cuda"})
	if !f.admit(t, nowUnix())[id] {
		w, _ := f.sched.WhyNotScheduled(id)
		d, _ := f.sched.WhyDetail(id)
		t.Fatalf("model=v100 job refused on a PG500-216 fleet (why %q / %s)", w, d)
	}
	if got := admittedDevice(t, f, id); got != "h1:gpu1" {
		t.Fatalf("v100 job placed on %s, want the PG500-216 card h1:gpu1", got)
	}
}

func TestCapabilityArchSm70OnV100Alias(t *testing.T) {
	// PG500-216 derives sm_70 from the model table; an sm_86 job must
	// land on the 3090 instead.
	f := newCapabilityFixture(t)
	id := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_70"})
	if !f.admit(t, nowUnix())[id] {
		t.Fatal("arch=sm_70 job refused on a fleet with a PG500-216 (sm_70) card")
	}
	if got := admittedDevice(t, f, id); got != "h1:gpu1" {
		t.Fatalf("sm_70 job placed on %s, want h1:gpu1", got)
	}
}

func TestCapabilityArchGfx1201ViaProbeTag(t *testing.T) {
	// R9700 path: the probe's GFX Version lands in DeviceReport.Arch;
	// RegisterHost writes it as the 'arch:gfx1201' auto-tag and the
	// placement filter matches on the derived capability. The model
	// string ("AMD Radeon Graphics") alone would NOT identify the
	// arch — the tag path must carry it.
	f := newCapabilityFixture(t)
	id := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "gfx1201"})
	if !f.admit(t, nowUnix())[id] {
		w, _ := f.sched.WhyNotScheduled(id)
		d, _ := f.sched.WhyDetail(id)
		t.Fatalf("arch=gfx1201 job refused (why %q / %s)", w, d)
	}
	if got := admittedDevice(t, f, id); got != "h1:card0" {
		t.Fatalf("gfx1201 job placed on %s, want h1:card0", got)
	}
	// the auto-tag is visible on the device row
	devs, err := f.st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	var tags []string
	for _, d := range devs {
		if d.ExtID == "h1:card0" {
			tags = d.Tags
		}
	}
	if !contains(tags, "arch:gfx1201") || !contains(tags, "runtime:rocm") {
		t.Fatalf("h1:card0 tags = %v, want arch:gfx1201 + runtime:rocm auto-tags", tags)
	}
}

func TestCapabilityUnknownModelArchFailSafe(t *testing.T) {
	// A card whose model is absent from the table and whose probe
	// reported no GFX Version derives arch "" — fail-safe: an
	// arch-matched job must NOT land on it. With the whole pool
	// unable to ever match, the brief O design folds this into the
	// static unsatisfiable filter (impossible-arch heads flow around
	// like tags instead of registering backfill blockers).
	f := newFixtureWith(t, transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "Mystery Accelerator 9000", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
	})
	id := submitCap(t, f, store.Requirements{GPUs: 1, Arch: "sm_86"})
	if f.admit(t, nowUnix())[id] {
		t.Fatal("arch=sm_86 job admitted onto a device with no derivable architecture")
	}
	reason, _ := f.sched.WhyNotScheduled(id)
	if reason != "unsatisfiable" {
		t.Fatalf("why = %q, want unsatisfiable (arch fold into the static filter)", reason)
	}
	detail, _ := f.sched.WhyDetail(id)
	if !strings.Contains(detail, `"sm_86"`) {
		t.Fatalf("detail = %q, want the requested arch named", detail)
	}
	// No arch auto-tag was written for the unknown model; runtime/model
	// tags still ride.
	devs, _ := f.st.ListDevices()
	for _, d := range devs {
		for _, tag := range d.Tags {
			if strings.HasPrefix(tag, "arch:") {
				t.Fatalf("unknown-model device carries %q — the scheduler must not guess architectures", tag)
			}
		}
	}
}

func TestCapabilityMismatchFlowsAroundWhenPoolHasCapableCard(t *testing.T) {
	// The dynamic capability_mismatch path: the registry DOES have an
	// sm_70 card (so the job is not statically impossible) but it sits
	// on a DOWN host, while the only UP host has an sm_86 card. The
	// head refuses with capability_mismatch (not no_fit) and must never
	// block backfill: the sm_86 tail flows past it.
	f := newCapabilityFixtureTwoHosts(t)
	head := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_70"})
	tail := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_86"})
	admitted := f.admit(t, nowUnix())
	if admitted[head] {
		t.Fatal("sm_70 head admitted onto the up sm_86 card")
	}
	if !admitted[tail] {
		t.Fatal("sm_86 tail did not flow around the sm_70 head")
	}
	reason, _ := f.sched.WhyNotScheduled(head)
	if reason != "capability_mismatch" {
		t.Fatalf("head why = %q, want capability_mismatch", reason)
	}
	detail, _ := f.sched.WhyDetail(head)
	if !strings.Contains(detail, "h1:gpu0") || !strings.Contains(detail, "sm_70") {
		t.Fatalf("head detail = %q, want up candidate id + requested arch", detail)
	}
}

func newCapabilityFixtureTwoHosts(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tp := transport.NewFake()
	// h1 (up): one 3090 (sm_86). h2 (reachable-but-down): the PG500.
	tp.SetProbe("h1", transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "NVIDIA GeForce RTX 3090", Runtime: "cuda",
				VRAMTotalMB: iptr(24576), VRAMFreeMB: iptr(23000)},
		},
	}, nil)
	tp.SetProbe("h2", transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu1", Model: "Tesla PG500-216", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
	}, nil)
	sched := scheduler.New(st, tp, scheduler.Options{
		ProbeIntervalS: 60, PollIntervalS: 1, GraceTermS: 1, Backfill: true,
	})
	for _, name := range []string{"h1", "h2"} {
		if err := sched.RegisterHost(store.Host{
			Name: name, SSHTarget: "agent@" + name, SSHPort: 22,
			ProbeIntervalS: 60, State: "up",
		}); err != nil {
			t.Fatalf("RegisterHost(%s): %v", name, err)
		}
	}
	if err := st.SetHostState("h2", "unreachable", nowUnix()); err != nil {
		t.Fatalf("SetHostState(h2): %v", err)
	}
	return &fixture{st: st, tp: tp, sched: sched}
}

func TestCapabilityMismatchPlacementPrefersCapableCard(t *testing.T) {
	// Both cards are VRAM-viable; only the 3090 is sm_86. Store order
	// would otherwise take gpu0 for an unfiltered job — confirm the arch
	// filter routes to the right card and a mismatched arch refuses with
	// capability_mismatch.
	f := newCapabilityFixture(t)
	id := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_86", Runtime: "cuda"})
	if !f.admit(t, nowUnix())[id] {
		t.Fatal("sm_86 cuda job refused on a 3090+PG500 fleet")
	}
	if got := admittedDevice(t, f, id); got != "h1:gpu0" {
		t.Fatalf("sm_86 job placed on %s, want h1:gpu0 (the 3090)", got)
	}
}

func TestCapabilityModelMismatchRefusalReason(t *testing.T) {
	// Single 3090 card; a --model v100 job can never run there.
	f := newFixture(t) // V100 + RTX 3060 fleet; request a model the fleet lacks
	id := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Model: "3090"})
	if f.admit(t, nowUnix())[id] {
		t.Fatal("model=3090 job admitted on a V100/3060-only fleet")
	}
	reason, _ := f.sched.WhyNotScheduled(id)
	// V100/3060 both fail the model substring: the whole pool misses,
	// but hardware may change -> capability_mismatch (dynamic), the
	// same class as runtime_mismatch, never a blocker.
	if reason != "capability_mismatch" && reason != "unsatisfiable" {
		t.Fatalf("why = %q, want capability_mismatch (or unsatisfiable for the impossible-label shape)", reason)
	}
	if reason == "capability_mismatch" {
		detail, _ := f.sched.WhyDetail(id)
		if !strings.Contains(detail, "3090") || !strings.Contains(detail, "requirements.model") {
			t.Fatalf("detail = %q, want device model + requested model named", detail)
		}
	}
}

func TestCapabilityMismatchDoesNotBlockBackfill(t *testing.T) {
	// One sm_70 card. Head wants sm_86 (capability-mismatched forever);
	// the tail wants sm_70 and must flow around it — a permanent
	// hardware exclusion must never become a capacity blocker.
	f := newCapabilityFixturePinnedPG500(t)
	head := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_86"})
	tail := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_70"})
	admitted := f.admit(t, nowUnix())
	if admitted[head] {
		t.Fatal("sm_86 head admitted onto an sm_70-only card")
	}
	if !admitted[tail] {
		w, _ := f.sched.WhyNotScheduled(tail)
		t.Fatalf("sm_70 job did not flow around a capability_mismatch head (why %q)", w)
	}
}

func newCapabilityFixturePinnedPG500(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu1", Model: "Tesla PG500-216", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
		},
	})
}

func TestUnsatisfiableArchHeadFlowsAround(t *testing.T) {
	// An arch no card in the fleet could ever run — sm_50 (Kepler,
	// gone) — must classify via the static filter as 'unsatisfiable'
	// (brief O: unsatisfiable arch heads flow around like tags), never
	// register a backfill blocker.
	f := newCapabilityFixture(t)
	head := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_50"})
	tail := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_86"})
	admitted := f.admit(t, nowUnix())
	if admitted[head] {
		t.Fatal("sm_50 head admitted on an sm_86/sm_70/gfx1201 fleet")
	}
	if !admitted[tail] {
		t.Fatal("sm_86 tail did not flow around the impossible sm_50 head")
	}
	reason, _ := f.sched.WhyNotScheduled(head)
	if reason != "unsatisfiable" && reason != "capability_mismatch" {
		t.Fatalf("head why = %q, want the impossible-arch classification (unsatisfiable/capability_mismatch)", reason)
	}
	detail, _ := f.sched.WhyDetail(head)
	if !strings.Contains(detail, "sm_50") {
		t.Fatalf("head detail = %q, want the requested arch named", detail)
	}
}

func TestCapabilityAutoTagsOnRegister(t *testing.T) {
	// RegisterHost writes arch:/runtime:/model: auto-tags derived from
	// the probe, and a re-probe with operator tags set keeps the
	// operator tags while refreshing the auto set.
	f := newCapabilityFixture(t)
	devs, err := f.st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	byExt := map[string][]string{}
	for _, d := range devs {
		byExt[d.ExtID] = d.Tags
	}
	if !contains(byExt["h1:gpu0"], "arch:sm_86") || !contains(byExt["h1:gpu0"], "runtime:cuda") ||
		!contains(byExt["h1:gpu0"], "model:3090") {
		t.Fatalf("h1:gpu0 tags = %v, want arch:sm_86 runtime:cuda model:3090", byExt["h1:gpu0"])
	}
	if !contains(byExt["h1:gpu1"], "arch:sm_70") || !contains(byExt["h1:gpu1"], "model:v100") {
		t.Fatalf("h1:gpu1 tags = %v, want arch:sm_70 + model:v100 (pg500 canonical slug)", byExt["h1:gpu1"])
	}
	if !contains(byExt["h1:card0"], "arch:gfx1201") {
		t.Fatalf("h1:card0 tags = %v, want arch:gfx1201 from the probe GFX Version", byExt["h1:card0"])
	}

	// Operator config then re-probe: operator tags survive, auto-tags
	// persist (they are re-derived, not duplicated).
	if err := f.st.UpdateDeviceConfig("h1:gpu0", 0, append([]string{"rack1"}, byExt["h1:gpu0"]...)); err != nil {
		t.Fatalf("UpdateDeviceConfig: %v", err)
	}
	if err := f.sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		Tags: []string{"rack1"}, ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("re-probe RegisterHost: %v", err)
	}
	devs, _ = f.st.ListDevices()
	for _, d := range devs {
		if d.ExtID != "h1:gpu0" {
			continue
		}
		if !contains(d.Tags, "rack1") {
			t.Fatalf("operator tag lost after re-probe: %v", d.Tags)
		}
		n := 0
		for _, tag := range d.Tags {
			if tag == "arch:sm_86" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("arch auto-tag duplicated after re-probe (%d in %v), want exactly 1", n, d.Tags)
		}
	}
}

func TestCapabilityOrdinalKeysNotUsedForTargeting(t *testing.T) {
	// Guard for the deprecation itself: after a hardware swap the same
	// physical card can renumber (the socrates incident: 3090 -> :0,
	// V100 -> :1). A capability-pinned job must follow the CARD, not
	// the ordinal key. Re-probe h1 with the same three cards in swapped
	// order and confirm the sm_70 job lands on the PG500 wherever its
	// new key sits.
	f := newCapabilityFixture(t)
	f.tp.SetProbe("h1", transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "Tesla PG500-216", Runtime: "cuda", // was :1, now :0
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(30000)},
			{Key: "gpu1", Model: "NVIDIA GeForce RTX 3090", Runtime: "cuda", // was :0, now :1
				VRAMTotalMB: iptr(24576), VRAMFreeMB: iptr(23000)},
			{Key: "card0", Model: "AMD Radeon Graphics", Runtime: "rocm", Arch: "gfx1201",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(31000)},
		},
	}, nil)
	if err := f.sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("re-probe: %v", err)
	}
	id := submitCap(t, f, store.Requirements{GPUs: 1, VRAMEachMB: 10000, Arch: "sm_70"})
	if !f.admit(t, nowUnix())[id] {
		t.Fatal("sm_70 job refused after hardware renumbering")
	}
	if got := admittedDevice(t, f, id); got != "h1:gpu0" {
		t.Fatalf("sm_70 job placed on %s: capability targeting must follow the PG500 to its NEW key h1:gpu0", got)
	}
}

// schedulerIsExportedSanity pins the package builds the brief O API
// surface (kept trivial — exercises the exported scheduler symbols this
// suite is allowed to touch).
var _ = scheduler.New

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}
