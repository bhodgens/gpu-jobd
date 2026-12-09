package transport_test

// Parser fixtures for F6. These string constants mirror the exact output
// shapes documented in docs/transport.md "probe (inventory)"; per
// 02-probes.md, the parser implementation must parse THESE fixtures
// (contract via fixture, not prose).

import (
	"testing"

	"gpu-jobd/internal/transport"
)

//	nvidia-smi --query-gpu=index,name,memory.total,memory.free \
//	  --format=csv,noheader,nounits
const nvidiaSmiFixture = `0, Tesla V100-SXM2, 32768, 30000
1, GeForce RTX 3060, 12288, 11000
`

// Header line + blank + malformed row: must be tolerated/skipped, not panic.
const nvidiaSmiMalformedFixture = `index, name, memory.total [MiB], memory.free [MiB]
0, Tesla V100-SXM2, 32768, 30000

not-a-gpu-row
1, GeForce RTX 3060, 12288, 11000
`

// rocm-smi --showmeminfo vram --json (representative modern shape).
const rocmSmiJSONFixture = `{
  "card0": {
    "vram": {
      "total": "32768",
      "used": "2768",
      "free": "30000"
    },
    "name": "AMD Instinct MI210"
  }
}
`

// sysctl hw.ncpu hw.memsize (macOS/BSD shape; /proc equivalents on Linux).
const sysctlFixture = `hw.ncpu: 24
hw.memsize: 68719476736
`

func wantPtr(v int64) *int64 { return &v }

// T3 / F6: ParseNvidiaSmi over a real two-GPU CSV snippet.
func TestParseNvidiaSmi(t *testing.T) {
	reports, err := transport.ParseNvidiaSmi([]byte(nvidiaSmiFixture))
	if err != nil {
		t.Fatalf("ParseNvidiaSmi: unexpected error: %v", err)
	}
	if len(reports) != 2 {
		t.Fatalf("ParseNvidiaSmi: got %d reports, want 2", len(reports))
	}

	v100 := reports[0]
	if v100.Key != "0" {
		t.Errorf("report[0].Key = %q, want %q", v100.Key, "0")
	}
	if v100.Model != "Tesla V100-SXM2" {
		t.Errorf("report[0].Model = %q, want %q", v100.Model, "Tesla V100-SXM2")
	}
	if v100.Runtime != "cuda" {
		t.Errorf("report[0].Runtime = %q, want %q", v100.Runtime, "cuda")
	}
	if v100.VRAMTotalMB == nil || *v100.VRAMTotalMB != 32768 {
		t.Errorf("report[0].VRAMTotalMB = %v, want 32768", v100.VRAMTotalMB)
	}
	if v100.VRAMFreeMB == nil || *v100.VRAMFreeMB != 30000 {
		t.Errorf("report[0].VRAMFreeMB = %v, want 30000", v100.VRAMFreeMB)
	}

	rtx := reports[1]
	if rtx.Key != "1" || rtx.Model != "GeForce RTX 3060" {
		t.Errorf("report[1] = Key %q Model %q, want Key 1 / RTX 3060", rtx.Key, rtx.Model)
	}
	if rtx.Runtime != "cuda" {
		t.Errorf("report[1].Runtime = %q, want %q", rtx.Runtime, "cuda")
	}
	if rtx.VRAMTotalMB == nil || *rtx.VRAMTotalMB != 12288 || rtx.VRAMFreeMB == nil || *rtx.VRAMFreeMB != 11000 {
		t.Errorf("report[1].VRAM = %+v/%+v, want 12288/11000", rtx.VRAMTotalMB, rtx.VRAMFreeMB)
	}
}

// T3 / F6: ParseNvidiaSmi tolerates header, blank, and malformed lines
// gracefully - no panic, valid rows still parsed.
func TestParseNvidiaSmiMalformedLines(t *testing.T) {
	reports, err := transport.ParseNvidiaSmi([]byte(nvidiaSmiMalformedFixture))
	if err != nil {
		t.Fatalf("ParseNvidiaSmi: unexpected error on malformed fixture: %v", err)
	}
	if len(reports) != 2 {
		t.Fatalf("ParseNvidiaSmi: got %d reports, want 2 (valid rows only)", len(reports))
	}
	if reports[0].Key != "0" || reports[1].Key != "1" {
		t.Errorf("ParseNvidiaSmi: Keys = %q,%q; want 0,1", reports[0].Key, reports[1].Key)
	}
}

// T3 / F6: ParseRocmSmiJSON over the fixture JSON shape.
func TestParseRocmSmiJSON(t *testing.T) {
	reports, err := transport.ParseRocmSmiJSON([]byte(rocmSmiJSONFixture))
	if err != nil {
		t.Fatalf("ParseRocmSmiJSON: unexpected error: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("ParseRocmSmiJSON: got %d reports, want 1", len(reports))
	}
	r := reports[0]
	if r.Runtime != "rocm" {
		t.Errorf("report.Runtime = %q, want %q", r.Runtime, "rocm")
	}
	if r.VRAMTotalMB == nil || *r.VRAMTotalMB != 32768 {
		t.Errorf("report.VRAMTotalMB = %v, want 32768", r.VRAMTotalMB)
	}
	if r.VRAMFreeMB == nil || *r.VRAMFreeMB != 30000 {
		t.Errorf("report.VRAMFreeMB = %v, want 30000", r.VRAMFreeMB)
	}
}

// T3 / F6: ParseSysctl extracts core count and total memory in MiB.
func TestParseSysctl(t *testing.T) {
	cores, memMB, err := transport.ParseSysctl([]byte(sysctlFixture))
	if err != nil {
		t.Fatalf("ParseSysctl: unexpected error: %v", err)
	}
	if cores != 24 {
		t.Errorf("cores = %d, want 24", cores)
	}
	// 68719476736 bytes = 65536 MiB.
	if memMB != 65536 {
		t.Errorf("memMB = %d, want 65536", memMB)
	}
}

// T3 / F6: ParseSysctl on garbage must not panic; error or zero values ok.
func TestParseSysctlGarbage(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("ParseSysctl panicked on garbage input: %v", r)
		}
	}()
	cores, memMB, err := transport.ParseSysctl([]byte("not: parseable: at: all\n"))
	if err != nil {
		return // graceful error is acceptable
	}
	if cores != 0 || memMB != 0 {
		t.Errorf("ParseSysctl on garbage: cores=%d memMB=%d with nil error; want error or zeros", cores, memMB)
	}
}

// Guard against unused helper warnings if fixtures change shape.
var _ = wantPtr
