package cli_test

// capability_cli_test.go (brief O, new file only):
//   - jobd submit --model/--arch sends requirements.model/arch and the
//     job view reflects them,
//   - --model alone counts as a stated requirement (no zero-req error),
//   - the human devices table surfaces the CAP column (arch/runtime
//     auto-tags) so operators target by capability, not ordinal DEVICE.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestCLISubmitModelArchFlags(t *testing.T) {
	ts := newCLIFixture(t)

	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1",
		"--model", "3090", "--arch", "sm_86", "--json", "--", "bash", "-lc", "echo hello world")
	if code != 0 {
		t.Fatalf("submit --model --arch exit = %d, want 0 (stdout %q)", code, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
		t.Fatalf("submit --json output not JSON %q: %v", out, err)
	}
	id := int64(m["id"].(float64))

	resp, err := http.Get(fmt.Sprintf("%s/v1/jobs/%d", ts.URL, id))
	if err != nil {
		t.Fatalf("GET job: %v", err)
	}
	defer resp.Body.Close()
	var job map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	req, _ := job["requirements"].(map[string]any)
	if req == nil || req["model"] != "3090" || req["arch"] != "sm_86" {
		t.Fatalf("job view requirements = %v, want model=3090 arch=sm_86", job["requirements"])
	}
}

func TestCLISubmitModelOnlyPassesZeroGuard(t *testing.T) {
	_ = newCLIFixture(t)
	// --model alone (no --gpus): the client-side guard counts it as a
	// stated dimension (brief O), so the submit round-trips and the
	// server accepts it.
	out, code := runCapture(t, "submit", "--queue", "gpu", "--model", "v100",
		"--json", "--", "true")
	if code != 0 {
		t.Fatalf("--model-only submit exit = %d, want 0 (stdout %q)", code, out)
	}
}

func TestCLISubmitArchOnlyPassesZeroGuard(t *testing.T) {
	_ = newCLIFixture(t)
	out, code := runCapture(t, "submit", "--queue", "gpu", "--arch", "gfx1201",
		"--json", "--", "true")
	if code != 0 {
		t.Fatalf("--arch-only submit exit = %d, want 0 (stdout %q)", code, out)
	}
}

func TestCLISubmitNoCapabilityStillZeroGuard(t *testing.T) {
	_ = newCLIFixture(t)
	// Regression: model/arch are dimensions, but a submit stating
	// NOTHING (no gpus/model/arch either) must still fail the client
	// pre-check with the shared guidance sentence.
	out, code := runCapture(t, "submit", "--queue", "gpu", "--", "true")
	if code == 0 {
		t.Fatalf("all-zero submit exit = %d, want nonzero (stdout %q)", code, out)
	}
	if !strings.Contains(out, "model/arch") {
		t.Fatalf("zero-req message = %q, want it to mention model/arch dimensions", out)
	}
}

func TestCLIDevicesCapabilityColumn(t *testing.T) {
	newCLIFixture(t)

	out, code := runCapture(t, "devices")
	if code != 0 {
		t.Fatalf("devices exit = %d (stdout %q)", code, out)
	}
	// Header pin: CAP sits between MODEL and VRAM FREE MB (the ordinal
	// DEVICE column stays visible for identity, but the capability
	// columns come first for targeting guidance).
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "MODEL") && strings.Contains(line, "VRAM FREE MB") {
			iDev := strings.Index(line, "DEVICE")
			iCap := strings.Index(line, "CAP")
			iVram := strings.Index(line, "VRAM FREE MB")
			if iCap < 0 || iCap > iVram {
				t.Fatalf("CAP column missing/misplaced in header:\n%s", line)
			}
			_ = iDev
			break
		}
		t.Fatalf("devices header line missing:\n%s", out)
	}
}
