package transport

// probe_command_test.go — issue #9 gates: the ssh probe wraps every GPU-tool
// query in a bounded timeout so a hung rocm-smi --showpids (observed live on
// borg: froze the session, device stamps aged 10h) degrades to a timeout
// SENTINEL section (unknown verdict) instead of stalling the probe tick or —
// worse — emitting an empty section the tri-state parser would read as an
// authoritative "card idle" mark.

import (
	"os/exec"
	"strings"
	"testing"
)

func TestProbeCommandGuardsEveryGPUQuery(t *testing.T) {
	cmd := probeCommand()

	// The shim must be defined before first use (one session, sequential).
	if idx := strings.Index(cmd, "tmo(){"); idx < 0 {
		t.Fatal("probe command lacks the tmo timeout shim")
	} else if strings.Contains(cmd[:idx], "tmo 15 ") {
		t.Fatal("tmo used before its definition")
	}

	// Every GPU-tool invocation runs under tmo with a bounded duration and
	// echoes the sentinel on exit 124 (timeout kill).
	for _, tool := range []string{
		"nvidia-smi --query-gpu",
		"nvidia-smi --query-compute-apps",
		"rocm-smi --showmeminfo",
		"rocm-smi --showproductname",
		"rocm-smi --showpids",
	} {
		for i, seg := range strings.Split(cmd, "; ") {
			if !strings.Contains(seg, tool) {
				continue
			}
			if !strings.Contains(seg, "tmo 15 "+tool) {
				t.Errorf("GPU query unguarded at segment %d: %q", i, seg)
			}
			if !strings.Contains(seg, probeTimeoutSentinel) {
				t.Errorf("guarded query lacks the timeout sentinel at segment %d: %q", i, seg)
			}
		}
	}

	// Section markers unchanged (the aggregator splits on these).
	for _, marker := range []string{secCUDA, secCUDAApps, secROCM, secRocmPIDs, secSysctl} {
		if !strings.Contains(cmd, marker) {
			t.Errorf("probe command lost marker %q", marker)
		}
	}
}

func TestProbeCommandIsPOSIXShRunnable(t *testing.T) {
	// sh -n proves the composed command parses on a POSIX shell (the shim
	// function syntax is the risky part). /bin/sh exists on every target.
	if err := exec.Command("/bin/sh", "-n", "-c", probeCommand()).Run(); err != nil {
		t.Fatalf("probe command fails sh -n parse: %v", err)
	}
}

func TestProbeSentinelShimBehavior(t *testing.T) {
	// Behavior gate for the exact shell shape the probe emits: a hung
	// command under `timeout` exits with 124, the ||-group echoes the
	// sentinel and ends true (clean session status), and the NEXT marker
	// still prints.
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("coreutils timeout unavailable on this host (macOS): shim falls through to a bare call by design")
	}
	sh := `tmo(){ timeout "$@"; }; ` +
		`echo ===A===; tmo 1 sh -c 'sleep 30' 2>/dev/null || { [ $? -eq 124 ] && echo '` + probeTimeoutSentinel + `'; true; }; echo ===B===`
	out, err := exec.Command("/bin/sh", "-c", sh).CombinedOutput()
	if err != nil {
		t.Fatalf("shim run: %v out=%s", err, out)
	}
	got := string(out)
	if !strings.Contains(got, "===A===") || !strings.Contains(got, "===B===") {
		t.Fatalf("hung query suppressed the following marker: %q", got)
	}
	if !strings.Contains(got, probeTimeoutSentinel) {
		t.Fatalf("hung query did not emit the sentinel: %q", got)
	}
	if strings.Contains(got, "sleep") {
		t.Fatalf("hung query leaked output into the section: %q", got)
	}
}

func TestAssembleInventoryRocmSentinelMeansUnknown(t *testing.T) {
	// Issue #9 round 2 gate: a sentinel ROCM_PIDS section (query killed by
	// timeout) must yield nil ForeignPIDs (unknown) on every rocm device —
	// NOT the explicit empty slice an empty section yields (authoritative
	// clean). A hung rocm-smi must never clear a stale occupied mark.
	// The ROCM main section also carries a sentinel line among live JSON:
	// stripping must keep the parseable half working.
	out := secCUDA + "\n" + secCUDAApps + "\n" +
		secROCM + "\n" + probeTimeoutSentinel + "\n" +
		`{"card0": {"Card Series": "R9700", "GFX Version": "gfx1201"}, "card1": {"Card Series": "8060S", "GFX Version": "gfx1151"}}` + "\n" +
		secRocmPIDs + "\n" + probeTimeoutSentinel + "\n" +
		secSysctl + "\nhw.ncpu: 16\nhw.memsize: 68719476736\n"
	inv, err := assembleInventory(out)
	if err != nil {
		t.Fatalf("assembleInventory(sentinel): %v", err)
	}
	if len(inv.Devices) != 2 {
		t.Fatalf("devices = %d, want 2 (mixed ROCM section must survive the sentinel line)", len(inv.Devices))
	}
	for _, d := range inv.Devices {
		if d.ForeignPIDs != nil {
			t.Errorf("%s ForeignPIDs = %v, want nil (hung query = unknown, not clean)", d.Key, d.ForeignPIDs)
		}
	}
}

func TestAssembleInventoryCudaSentinelAppsMeansUnknown(t *testing.T) {
	// Same rule on the nvidia side: cards listed (CUDA section fine) but
	// the compute-apps query timed out -> ForeignPIDs nil, not the
	// trusted-empty clean fill.
	out := secCUDA + "\n0, NVIDIA GeForce RTX 3090, 24576, 24124, GPU-abc\n" +
		secCUDAApps + "\n" + probeTimeoutSentinel + "\n" +
		secROCM + "\n" + secRocmPIDs + "\n" +
		secSysctl + "\nhw.ncpu: 12\nhw.memsize: 50200709120\n"
	inv, err := assembleInventory(out)
	if err != nil {
		t.Fatalf("assembleInventory(cuda sentinel): %v", err)
	}
	if len(inv.Devices) != 1 {
		t.Fatalf("devices = %d, want 1", len(inv.Devices))
	}
	if inv.Devices[0].ForeignPIDs != nil {
		t.Errorf("cuda device ForeignPIDs = %v, want nil (apps query hung)", inv.Devices[0].ForeignPIDs)
	}
}

func TestAssembleInventoryCudaEmptyAppsStillClean(t *testing.T) {
	// #94 regression pin re-asserted through the new code path: an EMPTY
	// apps section (tool ran, no rows) is still authoritative clean.
	out := secCUDA + "\n0, NVIDIA GeForce RTX 3090, 24576, 24124, GPU-abc\n" +
		secCUDAApps + "\n" +
		secROCM + "\n" + secRocmPIDs + "\n" +
		secSysctl + "\nhw.ncpu: 12\nhw.memsize: 50200709120\n"
	inv, err := assembleInventory(out)
	if err != nil {
		t.Fatalf("assembleInventory(empty apps): %v", err)
	}
	if inv.Devices[0].ForeignPIDs == nil {
		t.Fatal("empty apps section lost the trusted-clean fill (#94 behavior)")
	}
	if len(inv.Devices[0].ForeignPIDs) != 0 {
		t.Fatalf("ForeignPIDs = %v, want empty", inv.Devices[0].ForeignPIDs)
	}
}
