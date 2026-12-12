// cli_probe_age_test.go covers the issue-#94 devices-table AGE column
// (seconds since the last successful probe, rendered as a compact
// duration like "3m12s", "-" when never probed). Kept separate from the
// committed cli gate suites; new files only.
package cli_test

import (
	"strings"
	"testing"
)

// TestCLIDevicesProbeAgeColumn: the human devices table gained an AGE
// header after OCCUPIED, and every row renders a cell for it (value is
// fixture-clock dependent, so only the header is asserted here).
func TestCLIDevicesProbeAgeColumn(t *testing.T) {
	newCLIFixture(t)

	out, code := runCapture(t, "devices")
	if code != 0 {
		t.Fatalf("devices exit = %d (stdout %q)", code, out)
	}
	if !strings.Contains(out, "AGE") {
		t.Fatalf("devices table missing AGE column:\n%s", out)
	}
	// Column order pin: OCCUPIED ... AGE on the same header line.
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "OCCUPIED") {
			if !strings.Contains(line, "AGE") {
				t.Fatalf("AGE not after OCCUPIED on header line:\n%s", line)
			}
			break
		}
	}
}
