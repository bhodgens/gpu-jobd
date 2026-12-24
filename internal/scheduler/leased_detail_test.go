package scheduler_test

// leased_detail_test.go — issue #10 gate: the blocked_by_lease why
// detail must name the device that CAUSED the conflict (the sawLeased
// candidate), not the largest-VRAM viable candidate. Live incident:
// job 1046 (arch gfx1151) blocked on borg:card1 (slot 1/1 in use) got a
// detail naming socrates:1 — a CUDA V100 that cannot host the job at
// all — with self-contradictory "0/1 job slots in use".

import (
	"strings"
	"testing"

	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

func TestBlockedByLeaseDetailNamesConflictedDevice(t *testing.T) {
	// Mixed fleet: small rocm card (gfx1151, 512MB) + big cuda card
	// (V100, 32768MB). The job is arch-pinned to gfx1151, so ONLY the
	// small card can host it; the big card is VRAM-viable but
	// capability-rejected... which means it must NOT even reach the
	// sawLeased path — and the detail must name the small card.
	inv := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "card0", Model: "AMD Radeon 8060S Graphics", Runtime: "rocm", Arch: "gfx1151",
				VRAMTotalMB: iptr(512), VRAMFreeMB: iptr(360),
				ForeignPIDs: []transport.ForeignProcess{}},
			{Key: "gpu0", Model: "Tesla V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(32495),
				ForeignPIDs: []transport.ForeignProcess{}},
		},
	}
	f := newFixtureWith(t, inv)

	// Occupancy conflict on the small card: a running tenant holds it
	// (broker job, jobUse 1/1).
	blocker := f.submit(t, jobSpec{gpus: 1, vramEachMB: 128, estS: iptr(3600)})
	f.runToRunning(t, blocker, nowUnix())

	head := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 1, Arch: "gfx1151",
	}, iptr(3600))
	f.admit(t, nowUnix())

	if got := f.why(t, head); got != "blocked_by_lease" {
		t.Fatalf("why = %q, want blocked_by_lease", got)
	}
	detail, _ := f.sched.WhyDetail(head)
	if !strings.Contains(detail, "card0") {
		t.Fatalf("detail %q must name the CONFLICTED card (card0), issue #10", detail)
	}
	if strings.Contains(detail, "gpu0") || strings.Contains(detail, "V100") {
		t.Fatalf("detail %q names the non-hostable big card — issue #10 regression", detail)
	}
	if strings.Contains(detail, "0/1 job slots") {
		t.Fatalf("detail %q still carries the contradictory 0/1 framing", detail)
	}
	if !strings.Contains(detail, "1/1 job slots") {
		t.Fatalf("detail %q must show the real slot usage (1/1)", detail)
	}
}

func TestBlockedByLeaseDetailNamesLeaseHolderDevice(t *testing.T) {
	// Lease-conflict variant: the held device is named, not the biggest
	// idle one.
	f := newIdleProbedFixture(t)
	now := nowUnixT()
	// Hold the small card via the store directly (lease_acquire path is
	// api-level; the fleet only reads ActiveLeases).
	got, err := f.st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	var smallExt string
	for _, d := range got {
		if strings.HasSuffix(d.ExtID, "gpu1") {
			smallExt = d.ExtID
		}
	}
	if smallExt == "" {
		t.Fatal("no small card in fixture")
	}
	lease := store.Lease{
		Holder:    "issue10-test",
		DeviceIDs: []string{smallExt},
		// LastActivityAt must be fresh or the lease-activity sweep
		// (when enabled) expires the hold mid-test.
		LastActivityAt: &now,
		AcquiredAt:     now,
		State:          "held",
	}
	if _, err := f.st.CreateLease(lease); err != nil {
		t.Fatalf("CreateLease: %v", err)
	}
	// ActiveLeases must see it before the admit tick reads the fleet.
	held, err := f.st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases: %v", err)
	}
	found := false
	for _, l := range held {
		if l.ID != 0 && l.Holder == "issue10-test" {
			found = true
		}
	}
	if !found {
		t.Fatalf("lease not visible via ActiveLeases after create: %+v", held)
	}

	head := submitReq(t, f, store.Requirements{
		GPUs: 1, VRAMEachMB: 1000, Tags: []string{"model:3060"},
	}, iptr(3600))
	f.admit(t, now)
	if got := f.why(t, head); got != "blocked_by_lease" {
		w2 := f.why(t, head)
		t.Fatalf("why = %q (want blocked_by_lease; recheck=%q)", got, w2)
	}
	detail, _ := f.sched.WhyDetail(head)
	if !strings.Contains(detail, smallExt) {
		t.Fatalf("detail %q must name the lease-held card %s (issue #10)", detail, smallExt)
	}
	if !strings.Contains(detail, "issue10-test") {
		t.Fatalf("detail %q must name the lease holder", detail)
	}
}
