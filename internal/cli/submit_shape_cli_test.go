package cli_test

// submit_shape_cli_test.go covers brief S (cli half, new file):
//   - a bare zero-requirements submit to a non-cpu queue exits 1 with the
//     shared guidance sentence before any HTTP round-trip,
//   - --cpu-only bypasses the pre-check and the broker accepts it,
//   - the cpu queue with zero requirements stays legal,
//   - any single requirement flag (--mem etc.) satisfies the pre-check.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpu-jobd/internal/api"
)

func TestCLISubmitZeroReqsPreCheck(t *testing.T) {
	newCLIFixture(t)

	out, code := runCapture(t, "submit", "--queue", "gpu", "--json", "--", "true")
	if code == 0 {
		t.Fatalf("zero-req submit exit = 0, want nonzero (stdout %q)", out)
	}
	if !strings.Contains(out, api.ZeroRequirementsMessage) {
		t.Fatalf("output %q should carry the shared guidance sentence", out)
	}

	// Default queue (unset) is 'default' != cpu: same guard.
	out, code = runCapture(t, "submit", "--json", "--", "true")
	if code == 0 {
		t.Fatalf("bare default-queue submit exit = 0, want nonzero (stdout %q)", out)
	}
}

func TestCLISubmitCpuOnlyBypass(t *testing.T) {
	ts := newCLIFixture(t)

	out, code := runCapture(t, "submit", "--queue", "gpu", "--cpu-only", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("--cpu-only submit exit = %d, want 0 (stdout %q)", code, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
		t.Fatalf("--cpu-only submit output not JSON %q: %v", out, err)
	}
	// cpu_only is validation-only: the stored job view must not echo it.
	resp, err := http.Get(fmt.Sprintf("%s/v1/jobs/%d", ts.URL, int64(m["id"].(float64))))
	if err != nil {
		t.Fatalf("GET job: %v", err)
	}
	defer resp.Body.Close()
	var job map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if _, present := job["cpu_only"]; present {
		t.Fatalf("cpu_only leaked into the job view: %v", job)
	}
}

func TestCLISubmitCPUQueueZeroReqsLegal(t *testing.T) {
	newCLIFixture(t)

	out, code := runCapture(t, "submit", "--queue", "cpu", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("cpu-queue zero-req submit exit = %d, want 0 (stdout %q)", code, out)
	}
}

func TestCLISubmitAnyRequirementFlagPasses(t *testing.T) {
	newCLIFixture(t)

	// One stated dimension is enough — test --mem so the guard is not
	// just keyed on --gpus.
	out, code := runCapture(t, "submit", "--queue", "gpu", "--mem", "1024", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("--mem submit exit = %d, want 0 (stdout %q)", code, out)
	}
}
