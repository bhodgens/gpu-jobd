package cli_test

// runtime_cli_test.go (brief M, new file only):
//   - jobd submit --runtime cuda sends requirements.runtime and the job
//     view reflects it,
//   - a bad --runtime fails with exit 1 before the HTTP call,
//   - --runtime alone counts as a stated requirement (no zero-req error).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestCLISubmitRuntimeFlag(t *testing.T) {
	ts := newCLIFixture(t)

	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1",
		"--runtime", "rocm", "--json", "--", "bash", "-lc", "echo hello world")
	if code != 0 {
		t.Fatalf("submit --runtime rocm exit = %d, want 0 (stdout %q)", code, out)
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
	if req == nil || req["runtime"] != "rocm" {
		t.Fatalf("job view requirements = %v, want runtime=rocm", job["requirements"])
	}
}

func TestCLISubmitBadRuntime(t *testing.T) {
	_ = newCLIFixture(t)
	out, code := runCapture(t, "submit", "--queue", "gpu", "--runtime", "opencl",
		"--gpus", "1", "--", "true")
	if code == 0 {
		t.Fatalf("submit bad --runtime exit = %d, want nonzero (stdout %q)", code, out)
	}
	if !strings.Contains(out, "--runtime") || !strings.Contains(out, "cuda|rocm|none") {
		t.Fatalf("bad --runtime message = %q, want it to name the flag and the enum", out)
	}
}

func TestCLISubmitRuntimeOnlyPassesZeroGuard(t *testing.T) {
	_ = newCLIFixture(t)
	// --runtime alone (no --gpus): client-side guard counts it as a
	// stated dimension, so the CLI does not pre-reject the submit and
	// the server accepts it (runtime is a real placement constraint).
	out, code := runCapture(t, "submit", "--queue", "gpu", "--runtime", "cuda",
		"--json", "--", "true")
	if code != 0 {
		t.Fatalf("runtime-only submit exit = %d, want 0 (stdout %q)", code, out)
	}
}
