package transport

// Tests for the issue #94-class ROCm empty-occupancy fix: idle
// rocm-smi --showpids output (empty section or "{}") from a host whose
// ROCM section proves rocm-smi is alive must yield a NON-NIL empty
// ForeignPIDs slice on every rocm device (authoritative CLEAN, clears
// stale occupied marks), while garbage --showpids output keeps devices
// at nil (unknown). The committed gate fixtures elsewhere are untouched.

import (
	"strings"
	"testing"
)

// rocmCardsFixture is a real-shape `rocm-smi --showmeminfo vram --json`
// section listing card0 and card1 (flat byte-valued keys, the modern
// rocm-smi shape).
const rocmCardsFixture = `{
  "card0": {"VRAM Total Memory (B)": "34359738368", "VRAM Total Used Memory (B)": "2048"},
  "card1": {"VRAM Total Memory (B)": "34359738368", "VRAM Total Used Memory (B)": "1048576"}
}`

const sysctlFixture = `hw.ncpu: 16
hw.memsize: 68719476736
`

// buildProbeOut assembles marker-delimited probe output like SSH.Probe's
// combined command produces.
func buildProbeOut(cuda, cudaApps, rocm, rocmPids, sysctl string) string {
	var b strings.Builder
	write := func(marker, body string) {
		b.WriteString(marker + "\n")
		if body != "" {
			b.WriteString(body + "\n")
		}
	}
	write("===CUDA===", cuda)
	write("===CUDA_APPS===", cudaApps)
	write("===ROCM===", rocm)
	write("===ROCM_PIDS===", rocmPids)
	write("===SYSCTL===", sysctl)
	return b.String()
}

func deviceByKey(inv DeviceInventory, key string) (DeviceReport, bool) {
	for _, d := range inv.Devices {
		if d.Key == key {
			return d, true
		}
	}
	return DeviceReport{}, false
}

func TestParseRocmPIDsJSONTrustedEmpty(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		in      string
		wantErr bool
		wantNil bool // nil map = unknown verdict
		wantLen int  // entries when non-nil
	}{
		{"empty string", "", false, false, 0},
		{"newline only", "\n", false, false, 0},
		{"whitespace only", "  \t\n ", false, false, 0},
		{"empty object", "{}", false, false, 0},
		{"no pid entries", `{"card0": {"some": "field"}}`, false, false, 0},
		{"real shape", rocmPidsJSONFixtureStr, false, false, 1},
		{"leading banner before JSON", "WARN: warning\n" + `{"taskinfo": {"7": {"pid": 7, "card": "card0"}}}`, false, false, 1},
		{"garbage no json", "ERROR: unrecognized option", true, true, 0},
		{"truncated json", `{"taskinfo": {"1": `, true, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseRocmPIDsJSON([]byte(tc.in))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseRocmPIDsJSON(%q): err = nil, want error", tc.in)
				}
				if got != nil {
					t.Errorf("error case returned non-nil map %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRocmPIDsJSON(%q): unexpected error: %v", tc.in, err)
			}
			if tc.wantNil && got != nil {
				t.Fatalf("got %v, want nil map (unknown)", got)
			}
			if !tc.wantNil && got == nil {
				t.Fatalf("got nil map, want non-nil empty (trusted clean)")
			}
			if len(got) != tc.wantLen {
				t.Errorf("got %d keys, want %d (got=%v)", len(got), tc.wantLen, got)
			}
		})
	}
}

// rocmPidsJSONFixtureStr mirrors the committed fixture in
// occupancy_test.go (package transport_test can't export it; kept in
// sync with the taskinfo/pid-string shape there).
const rocmPidsJSONFixtureStr = `{
  "taskinfo": {
    "112233": {"pid": "112233", "process_name": "hipBLAS-app", "memory_usage": "1024"}
  }
}`

// ROCM_PIDS empty but ROCM lists card0/card1 -> both devices must get a
// NON-NIL empty ForeignPIDs slice (authoritative CLEAN). This is the
// borg:card0 live failure (occupied=false while the card looked idle
// despite stale marks / 97% full).
func TestAssembleInventoryRocmEmptyIsTrustedClean(t *testing.T) {
	t.Parallel()
	for _, empty := range []string{"", "{}", "\n \t "} {
		inv, err := assembleInventory(buildProbeOut("", "", rocmCardsFixture, empty, sysctlFixture))
		if err != nil {
			t.Fatalf("assembleInventory(ROCM_PIDS=%q): unexpected error: %v", empty, err)
		}
		for _, key := range []string{"card0", "card1"} {
			d, ok := deviceByKey(inv, key)
			if !ok {
				t.Fatalf("device %s missing from inventory %+v", key, inv.Devices)
			}
			if d.ForeignPIDs == nil {
				t.Errorf("ROCM_PIDS=%q: %s ForeignPIDs = nil, want non-nil empty slice (trusted clean)", empty, key)
			} else if len(d.ForeignPIDs) != 0 {
				t.Errorf("ROCM_PIDS=%q: %s ForeignPIDs = %v, want empty", empty, key, d.ForeignPIDs)
			}
		}
	}
}

// Garbage ROCm_PIDS output (no JSON document) from a probed-ROCm host
// must NOT fabricate a clean verdict: devices stay nil = unknown so
// stale marks are preserved rather than falsely cleared.
func TestAssembleInventoryRocmPidsGarbageStaysUnknown(t *testing.T) {
	t.Parallel()
	inv, err := assembleInventory(buildProbeOut("", "", rocmCardsFixture, "ERROR: rocm-smi crashed { partially", sysctlFixture))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, key := range []string{"card0", "card1"} {
		d, ok := deviceByKey(inv, key)
		if !ok {
			t.Fatalf("device %s missing", key)
		}
		if d.ForeignPIDs != nil {
			t.Errorf("%s ForeignPIDs = %v, want nil (unknown) on garbage pids output", key, d.ForeignPIDs)
		}
	}
}

// A host with rows attributed to card0 marks only card0 occupied. Under
// the busy-capture guard (2026-12), a NON-EMPTY parse result suppresses
// the per-runtime trusted-empty fill entirely: card1 stays nil (unknown)
// rather than getting a clean verdict while host-wide occupancy is only
// partly attributed and per-card attribution of the rest is unreliable.
func TestAssembleInventoryRocmPartialAttribution(t *testing.T) {
	t.Parallel()
	const pids = `{"taskinfo": {"55": {"pid": 55, "process_name": "trainer", "card": "card0"}}}`
	inv, err := assembleInventory(buildProbeOut("", "", rocmCardsFixture, pids, sysctlFixture))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	d0, _ := deviceByKey(inv, "card0")
	if len(d0.ForeignPIDs) != 1 || d0.ForeignPIDs[0].PID != 55 {
		t.Errorf("card0 ForeignPIDs = %v, want one process pid 55", d0.ForeignPIDs)
	}
	d1, _ := deviceByKey(inv, "card1")
	if d1.ForeignPIDs != nil {
		t.Errorf("card1 ForeignPIDs = %v, want nil (trusted-empty skipped while host busy)", d1.ForeignPIDs)
	}
}

// Regression: a cuda-only host (empty ROCM sections) must leave no rocm
// devices at all, and the cuda trusted-empty path must be unaffected by
// the rocm change.
func TestAssembleInventoryCudaOnlyHostUntouched(t *testing.T) {
	t.Parallel()
	const cuda = "0, Tesla V100-SXM2, 32768, 30000, GPU-aaaa\n1, Tesla V100-SXM2, 32768, 30000, GPU-bbbb\n"
	inv, err := assembleInventory(buildProbeOut(cuda, "", "", "", sysctlFixture))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, d := range inv.Devices {
		if d.Runtime == "rocm" {
			t.Fatalf("rocm device present on cuda-only host: %+v", d)
		}
		// uuidToKey non-nil + empty apps section -> trusted clean cuda.
		if d.ForeignPIDs == nil {
			t.Errorf("cuda device %s ForeignPIDs = nil, want trusted empty (apps query ran)", d.Key)
		}
	}
	// No ROCM section at all -> rocmProbed false -> even if pids were
	// garbage the run must not have errored (already asserted above).
}

// Regression: rocm cards listed but nvidia absent -> cuda-side nil must
// not leak a false clean onto cuda (no cuda devices exist) and rocm
// devices with unattributed catch-all pids land in HostForeign. Because
// the parse produced entries (host is busy), the trusted-empty fill is
// skipped: cards stay nil = unknown rather than being declared clean
// while an unattributable process occupies the host.
func TestAssembleInventoryRocmUnattributedGoesHostWide(t *testing.T) {
	t.Parallel()
	const pids = `{"taskinfo": {"9": {"pid": 9, "process_name": "mystery"}}}`
	inv, err := assembleInventory(buildProbeOut("", "", rocmCardsFixture, pids, sysctlFixture))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(inv.HostForeign) != 1 || inv.HostForeign[0].PID != 9 {
		t.Errorf("HostForeign = %v, want one entry pid 9", inv.HostForeign)
	}
	for _, key := range []string{"card0", "card1"} {
		d, _ := deviceByKey(inv, key)
		if d.ForeignPIDs != nil {
			t.Errorf("%s ForeignPIDs = %v, want nil (no clean verdict while host busy)", key, d.ForeignPIDs)
		}
	}
}

// rocmLivePidsFixture is the verbatim busy-state capture from borg
// 2026-12-16: the REAL `rocm-smi --showpids --json` shape is flat string
// entries keyed "PID<pid>" under a "system" object, value
// "<name>, <idx>, <used_bytes>, <n>, <label>". Before this parser branch
// it yielded an empty map = authoritative CLEAN while vllm held 31.5GB.
const rocmLivePidsFixture = `{"system": {"PID1518": "vllm, 0, 2097152, 0, unknown", "PID1585": "vllm::enginecor, 1, 33006878720, 0, unknown"}}
`

func TestParseRocmPIDsJSONLiveFlatShape(t *testing.T) {
	t.Parallel()
	got, err := ParseRocmPIDsJSON([]byte(rocmLivePidsFixture))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == nil {
		t.Fatalf("got nil map, want entries")
	}
	if len(got) != 1 {
		t.Fatalf("got %d keys, want 1 (catch-all only — idx is not reliable card attribution); got=%v", len(got), got)
	}
	procs := got[ForeignCatchAllKey]
	if len(procs) != 2 {
		t.Fatalf("catch-all has %d processes, want 2 (got=%v)", len(procs), procs)
	}
	byPID := map[int]ForeignProcess{}
	for _, p := range procs {
		byPID[p.PID] = p
	}
	// 2097152 bytes / 1MiB = 2 MiB; 33006878720 / 1MiB = 31477 MiB.
	if p, ok := byPID[1518]; !ok || p.Name != "vllm" || p.VRAMMB != 2 {
		t.Errorf("pid 1518 = %+v (found=%v), want {1518 vllm 2}", p, ok)
	}
	if p, ok := byPID[1585]; !ok || p.Name != "vllm::enginecor" || p.VRAMMB != 31477 {
		t.Errorf("pid 1585 = %+v (found=%v), want {1585 vllm::enginecor 31477}", p, ok)
	}
}

// Live flat-shape busy capture through assembleInventory: HostForeign
// carries both processes, and NO card gets a trusted-empty clean slice —
// the tool saw processes, so a per-card clean verdict would be a lie.
func TestAssembleInventoryRocmLiveBusyCardsStayUnknown(t *testing.T) {
	t.Parallel()
	inv, err := assembleInventory(buildProbeOut("", "", rocmCardsFixture, rocmLivePidsFixture, sysctlFixture))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(inv.HostForeign) != 2 {
		t.Fatalf("HostForeign = %v, want 2 entries", inv.HostForeign)
	}
	for _, key := range []string{"card0", "card1"} {
		d, ok := deviceByKey(inv, key)
		if !ok {
			t.Fatalf("device %s missing", key)
		}
		if d.ForeignPIDs != nil {
			t.Errorf("%s ForeignPIDs = %v, want nil (busy host: no clean verdict)", key, d.ForeignPIDs)
		}
	}
}

// Idle-state real capture: the same flat shape but with no PID entries
// (empty "system" object) stays the authoritative CLEAN verdict.
func TestParseRocmPIDsJSONLiveIdleFlatShape(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"{\"system\": {}}",
		"  \n{\"system\": {}}\r\n  ",
	} {
		got, err := ParseRocmPIDsJSON([]byte(in))
		if err != nil {
			t.Fatalf("ParseRocmPIDsJSON(%q): unexpected error: %v", in, err)
		}
		if got == nil {
			t.Fatalf("ParseRocmPIDsJSON(%q): got nil map, want non-nil empty (trusted clean)", in)
		}
		if len(got) != 0 {
			t.Errorf("ParseRocmPIDsJSON(%q): got %v, want no entries", in, got)
		}
	}
}

// Flat-shape robustness: leading banner + trailing newline, a name that
// is literally "unknown" normalizes to empty, PID keys with invalid or
// non-positive pids are ignored (and not consumed as entries), and a
// short value row still yields the pid.
func TestParseRocmPIDsJSONFlatShapeEdgeCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want []ForeignProcess // catch-all entries expected (empty = trusted-clean map)
	}{
		{
			name: "banner and trailing newline",
			in:   "WARN: rocm version 7.0\n{\"system\":{\"PID42\":\"app, 0, 1048576, 0, x\"}}\n\n",
			want: []ForeignProcess{{PID: 42, Name: "app", VRAMMB: 1}},
		},
		{
			name: "unknown name normalized",
			in:   `{"system":{"PID7":"unknown, 0, 0, 0, unknown"}}`,
			want: []ForeignProcess{{PID: 7}},
		},
		{
			name: "short row keeps pid",
			in:   `{"system":{"PID8":"solo"}}`,
			want: []ForeignProcess{{PID: 8, Name: "solo"}},
		},
		{
			name: "invalid pid keys ignored",
			in:   `{"system":{"PID":"x, 0, 1, 0, y","PIDabc":"x","PID0":"x, 0, 1, 0, y"}}`,
			want: nil,
		},
		{
			name: "bad bytes field leaves VRAMMB 0",
			in:   `{"system":{"PID9":"app, 0, N/A, 0, y"}}`,
			want: []ForeignProcess{{PID: 9, Name: "app"}},
		},
		{
			name: "mixed docs concatenate",
			in:   `{"system":{"PID1":"a, 0, 1048576, 0, y"}} {"system":{"PID2":"b, 0, 2097152, 0, y"}}`,
			want: []ForeignProcess{{PID: 1, Name: "a", VRAMMB: 1}, {PID: 2, Name: "b", VRAMMB: 2}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseRocmPIDsJSON([]byte(tc.in))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got == nil {
				t.Fatalf("got nil map, want non-nil")
			}
			if len(tc.want) == 0 {
				if len(got) != 0 {
					t.Fatalf("got %v, want trusted-clean empty map", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("got keys %v, want catch-all only", got)
			}
			procs := got[ForeignCatchAllKey]
			if len(procs) != len(tc.want) {
				t.Fatalf("got %d processes %v, want %d %v", len(procs), procs, len(tc.want), tc.want)
			}
			sorted := append([]ForeignProcess(nil), procs...)
			for i := range sorted {
				for j := i + 1; j < len(sorted); j++ {
					if sorted[j].PID < sorted[i].PID {
						sorted[i], sorted[j] = sorted[j], sorted[i]
					}
				}
			}
			for i, w := range tc.want {
				if sorted[i] != w {
					t.Errorf("process[%d] = %+v, want %+v", i, sorted[i], w)
				}
			}
		})
	}
}
