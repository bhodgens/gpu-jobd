package transport

// capability_probe_test.go (brief O, new file only): the rocm
// --showproductname document (already fetched by the probe and merged by
// card key with --showmeminfo) carries "GFX Version" — the card's
// compute architecture. ParseRocmSmiJSON must land it in
// DeviceReport.Arch (lowercased), and assembleInventory must carry it
// through the full marker-delimited probe output. Cards without a GFX
// field keep Arch empty (the scheduler's model table is the fallback).

import (
	"strings"
	"testing"
)

// rocmProductnameFixture mirrors the borg R9700 --showproductname
// capture shape merged onto the --showmeminfo card keys.
const rocmProductnameFixture = `{
  "card0": {"Card Series": "AMD Radeon AI PRO R9700", "GFX Version": "gfx1201"},
  "card1": {"Card Series": "AMD Radeon 8060S Graphics", "GFX Version": "gfx1151"}
}`

func TestParseRocmSmiJSONGFXVersion(t *testing.T) {
	t.Parallel()
	reports, err := ParseRocmSmiJSON([]byte(rocmCardsFixture + "\n" + rocmProductnameFixture))
	if err != nil {
		t.Fatalf("ParseRocmSmiJSON: %v", err)
	}
	if len(reports) != 2 {
		t.Fatalf("got %d reports, want 2", len(reports))
	}
	byKey := map[string]DeviceReport{}
	for _, r := range reports {
		byKey[r.Key] = r
	}
	if byKey["card0"].Arch != "gfx1201" {
		t.Fatalf("card0 Arch = %q, want gfx1201 (R9700)", byKey["card0"].Arch)
	}
	if byKey["card1"].Arch != "gfx1151" {
		t.Fatalf("card1 Arch = %q, want gfx1151 (Strix 8060S)", byKey["card1"].Arch)
	}
	// Card Series still wins for Model (unchanged behavior).
	if !strings.Contains(byKey["card0"].Model, "R9700") {
		t.Fatalf("card0 Model = %q, want the Card Series string", byKey["card0"].Model)
	}
	// VRAM from the merged meminfo doc survives the merge.
	if byKey["card0"].VRAMTotalMB == nil || *byKey["card0"].VRAMTotalMB == 0 {
		t.Fatal("card0 VRAMTotalMB lost after productname merge")
	}
}

func TestParseRocmSmiJSONGFXAbsentOrOddShape(t *testing.T) {
	t.Parallel()
	// No productname doc at all: Arch empty, cards still parse.
	reports, err := ParseRocmSmiJSON([]byte(rocmCardsFixture))
	if err != nil {
		t.Fatalf("meminfo-only parse: %v", err)
	}
	for _, r := range reports {
		if r.Arch != "" {
			t.Fatalf("%s Arch = %q, want empty without a productname doc", r.Key, r.Arch)
		}
	}
	// Mixed-case GFX value is normalised lower; an empty GFX value
	// stays empty.
	doc := `{"card0": {"GFX Version": "GFX1201"}, "card1": {"GFX Version": "   "}}`
	reports, err = ParseRocmSmiJSON([]byte(rocmCardsFixture + "\n" + doc))
	if err != nil {
		t.Fatalf("mixed-case parse: %v", err)
	}
	byKey := map[string]DeviceReport{}
	for _, r := range reports {
		byKey[r.Key] = r
	}
	if byKey["card0"].Arch != "gfx1201" {
		t.Fatalf("card0 Arch = %q, want lowercased gfx1201", byKey["card0"].Arch)
	}
	if byKey["card1"].Arch != "" {
		t.Fatalf("card1 Arch = %q, want empty for whitespace value", byKey["card1"].Arch)
	}
}

func TestAssembleInventoryCarriesArch(t *testing.T) {
	out := buildProbeOut("", "", rocmCardsFixture+"\n"+rocmProductnameFixture, "{}", sysctlFixture)
	inv, err := assembleInventory(out)
	if err != nil {
		t.Fatalf("assembleInventory: %v", err)
	}
	d, ok := deviceByKey(inv, "card0")
	if !ok {
		t.Fatalf("card0 missing from inventory: %v", inv.Devices)
	}
	if d.Arch != "gfx1201" {
		t.Fatalf("card0 Arch = %q, want gfx1201 through the full probe path", d.Arch)
	}
	// CUDA cards report no arch today (nvidia-smi has no such field).
	for _, r := range inv.Devices {
		if r.Runtime == "cuda" && r.Arch != "" {
			t.Fatalf("cuda device %s reports Arch %q, want empty", r.Key, r.Arch)
		}
	}
}
