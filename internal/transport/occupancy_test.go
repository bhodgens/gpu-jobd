package transport_test

// Occupancy-visibility fixtures and tests (brief B). These mirror the
// exact output shapes of `nvidia-smi --query-compute-apps`, the
// gpu_uuid-carrying `nvidia-smi --query-gpu`, and
// `rocm-smi --showpids --json`. The committed gate fixtures in
// probe_test.go / transport_test.go are untouched.

import (
	"context"
	"testing"

	"gpu-jobd/internal/transport"
)

// nvidia-smi --query-gpu=index,name,memory.total,memory.free,gpu_uuid
// --format=csv,noheader,nounits (5-column shape used by the occupancy probe).
const nvidiaSmiUUIDFixture = `0, Tesla V100-SXM2, 32768, 30000, GPU-8b5c114d-3747-a12a-e32d-1198745a1b0a
1, GeForce RTX 3060, 12288, 11000, GPU-9f4b2a3c-1d2e-3f40-5162-738495a6b7c8
`

// nvidia-smi --query-compute-apps=gpu_uuid,pid,process_name,used_memory
// --format=csv,noheader,nounits: two real rows on card uuid ...1b0a,
// one unattributable row (uuid unknown to the device query), plus
// malformed noise that must be skipped, not fatal.
const nvidiaAppsFixture = `GPU-8b5c114d-3747-a12a-e32d-1198745a1b0a, 4242, python3, 8192
GPU-8b5c114d-3747-a12a-e32d-1198745a1b0a, 4343, /usr/bin/train --cuda, 2048
gpu_uuid, pid, process_name, used_gpu_memory [MiB]
not,a,valid,row-with-no-pid
GPU-ffffffff-0000-0000-0000-000000000000, 9999, ghost, [N/A]
`

// rocm-smi --showpids --json (representative modern shape: entries keyed
// by pid, nested "taskinfo" objects, no reliable card attribution).
const rocmPidsJSONFixture = `{
  "taskinfo": {
    "112233": {
      "pid": "112233",
      "process_name": "hipBLAS-app",
      "memory_usage": "1024"
    },
    "445566": {
      "pid": "445566",
      "process_name": "rocm-train"
    }
  }
}
`

func TestParseNvidiaSmiWithUUIDs(t *testing.T) {
	reports, uuidToKey, err := transport.ParseNvidiaSmiWithUUIDs([]byte(nvidiaSmiUUIDFixture))
	if err != nil {
		t.Fatalf("ParseNvidiaSmiWithUUIDs: unexpected error: %v", err)
	}
	if len(reports) != 2 {
		t.Fatalf("ParseNvidiaSmiWithUUIDs: got %d reports, want 2", len(reports))
	}
	if reports[0].UUID != "GPU-8b5c114d-3747-a12a-e32d-1198745a1b0a" {
		t.Errorf("report[0].UUID = %q, want GPU-8b5c...", reports[0].UUID)
	}
	if len(uuidToKey) != 2 {
		t.Fatalf("uuidToKey has %d entries, want 2", len(uuidToKey))
	}
	if k, ok := uuidToKey["GPU-9f4b2a3c-1d2e-3f40-5162-738495a6b7c8"]; !ok || k != "1" {
		t.Errorf("uuidToKey[GPU-9f4b...] = %q,%v; want \"1\",true", k, ok)
	}
}

// ParseNvidiaSmi (gate signature) must be unaffected: 4-column rows still
// parse, and the no-uuid rows simply yield an empty mapping.
func TestParseNvidiaSmiWithUUIDsNoUUIDColumn(t *testing.T) {
	const fourCol = "0, Tesla V100-SXM2, 32768, 30000\n"
	reports, uuidToKey, err := transport.ParseNvidiaSmiWithUUIDs([]byte(fourCol))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(reports) != 1 || reports[0].UUID != "" {
		t.Fatalf("reports = %+v, want 1 report with empty UUID", reports)
	}
	if len(uuidToKey) != 0 {
		t.Errorf("uuidToKey = %v, want empty", uuidToKey)
	}
}

func TestParseNvidiaApps(t *testing.T) {
	uuidToKey := map[string]string{
		"GPU-8b5c114d-3747-a12a-e32d-1198745a1b0a": "0",
		"GPU-9f4b2a3c-1d2e-3f40-5162-738495a6b7c8": "1",
	}
	got, err := transport.ParseNvidiaApps([]byte(nvidiaAppsFixture), uuidToKey)
	if err != nil {
		t.Fatalf("ParseNvidiaApps: unexpected error: %v", err)
	}
	if got == nil {
		t.Fatalf("ParseNvidiaApps: got nil map, want entries")
	}

	// Two attributed processes on device key "0".
	if len(got["0"]) != 2 {
		t.Fatalf("ParseNvidiaApps: device \"0\" has %d processes, want 2 (got=%v)", len(got["0"]), got["0"])
	}
	p0 := got["0"][0]
	if p0.PID != 4242 || p0.Name != "python3" || p0.VRAMMB != 8192 {
		t.Errorf("device 0 process[0] = %+v, want {4242 python3 8192}", p0)
	}
	p1 := got["0"][1]
	if p1.PID != 4343 || p1.Name != "/usr/bin/train --cuda" || p1.VRAMMB != 2048 {
		t.Errorf("device 0 process[1] = %+v, want {4343 /usr/bin/train --cuda 2048}", p1)
	}

	// Unattributable uuid lands under the catch-all key, not a guessed card.
	if len(got[transport.ForeignCatchAllKey]) != 1 {
		t.Fatalf("catch-all key has %d processes, want 1 (got=%v)", len(got[transport.ForeignCatchAllKey]), got[transport.ForeignCatchAllKey])
	}
	ghost := got[transport.ForeignCatchAllKey][0]
	if ghost.PID != 9999 || ghost.Name != "ghost" || ghost.VRAMMB != 0 {
		t.Errorf("catch-all process = %+v, want {9999 ghost 0} ([N/A] mem -> 0)", ghost)
	}

	// Device with no processes and no rows: absent key, not an empty lie.
	if _, ok := got["1"]; ok {
		t.Errorf("device \"1\" present with %v; want absent (no rows)", got["1"])
	}
}

// Empty compute-apps output (tool absent OR nothing running) yields a nil
// map: occupancy unknown, never empty-ok.
func TestParseNvidiaAppsEmpty(t *testing.T) {
	got, err := transport.ParseNvidiaApps([]byte("\n"), map[string]string{"u": "0"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != nil {
		t.Errorf("got %v, want nil map on empty output", got)
	}
}

// Garbage must not panic and must not fabricate entries.
func TestParseNvidiaAppsGarbage(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("ParseNvidiaApps panicked on garbage input: %v", r)
		}
	}()
	got, err := transport.ParseNvidiaApps([]byte("total garbage\n\x00\x01,,,\n"), nil)
	if err != nil {
		return // graceful error ok
	}
	if len(got) != 0 {
		t.Errorf("got %v from garbage, want no entries", got)
	}
}

func TestParseRocmPIDsJSON(t *testing.T) {
	got, err := transport.ParseRocmPIDsJSON([]byte(rocmPidsJSONFixture))
	if err != nil {
		t.Fatalf("ParseRocmPIDsJSON: unexpected error: %v", err)
	}
	// No card attribution available in this shape: everything lands
	// host-wide under the catch-all key.
	if len(got) != 1 {
		t.Fatalf("got %d keys, want 1 (catch-all); got=%v", len(got), got)
	}
	procs := got[transport.ForeignCatchAllKey]
	if len(procs) != 2 {
		t.Fatalf("HostForeign catch-all has %d processes, want 2 (got=%v)", len(procs), procs)
	}
	byPID := map[int]transport.ForeignProcess{}
	for _, p := range procs {
		byPID[p.PID] = p
	}
	if p, ok := byPID[112233]; !ok || p.Name != "hipBLAS-app" || p.VRAMMB != 1024 {
		t.Errorf("pid 112233 = %+v (found=%v), want {112233 hipBLAS-app 1024}", p, ok)
	}
	if p, ok := byPID[445566]; !ok || p.Name != "rocm-train" || p.VRAMMB != 0 {
		t.Errorf("pid 445566 = %+v (found=%v), want {445566 rocm-train 0}", p, ok)
	}
}

// Malformed JSON is an error; empty/banner-only or no-entry JSON from a
// tool proven alive is a non-nil empty map = authoritative CLEAN
// (issue #94 class fix); neither path panics.
func TestParseRocmPIDsJSONEdgeCases(t *testing.T) {
	if _, err := transport.ParseRocmPIDsJSON([]byte("{not json")); err == nil {
		t.Errorf("malformed JSON: err = nil, want error")
	}
	for _, in := range []string{"", "\n", "   \n	 "} {
		got, err := transport.ParseRocmPIDsJSON([]byte(in))
		if err != nil {
			t.Errorf("empty input %q: unexpected error: %v", in, err)
		}
		if got == nil {
			t.Errorf("empty input %q: got nil map, want non-nil empty (trusted clean)", in)
		}
		if len(got) != 0 {
			t.Errorf("empty input %q: got %v, want no entries", in, got)
		}
	}
	// Valid JSON with no pid entries: non-nil empty map (clean verdict).
	got, err := transport.ParseRocmPIDsJSON([]byte(`{"card0": {"some": "field"}}`))
	if err != nil {
		t.Errorf("no-entry JSON: unexpected error: %v", err)
	}
	if got == nil {
		t.Errorf("no-entry JSON: got nil map, want non-nil empty (trusted clean)")
	}
}

// rocm shape WITH explicit card fields attributes to the named card key.
func TestParseRocmPIDsJSONCardAttribution(t *testing.T) {
	const withCards = `{"taskinfo": {"1": {"pid": 1, "process_name": "a", "card": "card0"}}}`
	got, err := transport.ParseRocmPIDsJSON([]byte(withCards))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got["card0"]) != 1 || got["card0"][0].PID != 1 || got["card0"][0].VRAMMB != 0 {
		t.Errorf("card0 = %v, want one process {1 a 0}", got["card0"])
	}
	if len(got[transport.ForeignCatchAllKey]) != 0 {
		t.Errorf("catch-all = %v, want empty when attributed", got[transport.ForeignCatchAllKey])
	}
}

// Gate compat: the Fake transport seam is unchanged — scripted inventories
// round-trip with the new optional fields and zero-value structs stay
// valid (nil ForeignPIDs/HostForeign = unknown, not empty-ok).
func TestFakeProbeCarriesForeignFields(t *testing.T) {
	f := transport.NewFake()
	total := int64(24576)
	free := int64(0)
	want := transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{
				Key: "0", Model: "NVIDIA RTX A5000", Runtime: "cuda",
				VRAMTotalMB: &total, VRAMFreeMB: &free,
				UUID:        "GPU-aaaa",
				ForeignPIDs: []transport.ForeignProcess{{PID: 777, Name: "stranger", VRAMMB: 12000}},
			},
			{Key: "1", Model: "NVIDIA RTX A5000", Runtime: "cuda", VRAMTotalMB: &total, VRAMFreeMB: &free},
		},
		CPUCores:    32,
		MemTotalMB:  131072,
		HostForeign: []transport.ForeignProcess{{PID: 99, Name: "mystery"}},
	}
	f.SetProbe("h1", want, nil)

	got, err := f.Probe(context.Background(), newTestHost())
	if err != nil {
		t.Fatalf("Fake.Probe: unexpected error: %v", err)
	}
	if got.Devices[0].ForeignPIDs == nil || got.Devices[0].ForeignPIDs[0].PID != 777 {
		t.Fatalf("Fake.Probe lost per-device ForeignPIDs: %+v", got.Devices[0])
	}
	if got.Devices[1].ForeignPIDs != nil {
		t.Errorf("unoccupied scripted device has ForeignPIDs %+v; want nil (unknown)", got.Devices[1].ForeignPIDs)
	}
	if len(got.HostForeign) != 1 || got.HostForeign[0].PID != 99 {
		t.Errorf("Fake.Probe HostForeign = %v, want one entry pid 99", got.HostForeign)
	}
}
