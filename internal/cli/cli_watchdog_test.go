// cli_watchdog_test.go extends the cli gate suite (cli_test.go,
// untouched) for the brief-D surface: submit --deadline/--stall-after/
// --allow-foreign, jobd beat, devices FOREIGN/OCCUPIED columns,
// jobd device config, lease acquire --expires-in, and the audit #14 fix
// (jobd mcp is wired to mcp.RunStdio, no longer a not-built stub).
package cli_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

// TestCLISubmitWatchdogFlags: submit --deadline 1m --stall-after 30s
// --allow-foreign produces a job whose HTTP view carries deadline_s=60,
// stall_after_s=30, requirements.allow_foreign=true.
func TestCLISubmitWatchdogFlags(t *testing.T) {
	ts := newCLIFixture(t)

	// (brief S edit: --gpus 1 — a bare zero-req gpu-queue submit exits 1
	// by design now; --allow-foreign alone is not a requirement dimension.)
	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--deadline", "1m",
		"--stall-after", "30s", "--allow-foreign", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit exit = %d, want 0 (stdout %q)", code, out)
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
	if job["deadline_s"] != float64(60) {
		t.Fatalf("deadline_s = %v, want 60", job["deadline_s"])
	}
	if job["stall_after_s"] != float64(30) {
		t.Fatalf("stall_after_s = %v, want 30", job["stall_after_s"])
	}
	req, _ := job["requirements"].(map[string]any)
	if req["allow_foreign"] != true {
		t.Fatalf("requirements.allow_foreign = %v, want true", req["allow_foreign"])
	}
}

// TestCLIBeat: seed a job through the CLI, then jobd beat <id> --json
// exits 0 with {"ok":true} output; beat of an unknown id exits nonzero.
func TestCLIBeat(t *testing.T) {
	ts := newCLIFixture(t)

	// (brief S edit: --gpus 1 — a bare zero-req gpu-queue submit exits 1
	// by design now.)
	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit exit = %d (stdout %q)", code, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
		t.Fatalf("submit output not JSON %q: %v", out, err)
	}
	id := int64(m["id"].(float64))

	out, code = runCapture(t, "beat", fmt.Sprint(id), "--json")
	if code != 0 {
		t.Fatalf("beat exit = %d, want 0 (stdout %q)", code, out)
	}
	var beat map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &beat); err != nil {
		t.Fatalf("beat --json output not JSON %q: %v", out, err)
	}
	if beat["ok"] != true {
		t.Fatalf("beat ok = %v, want true", beat["ok"])
	}

	// Unknown id: HTTP 404 -> nonzero exit.
	if _, code = runCapture(t, "beat", "424242"); code == 0 {
		t.Fatalf("beat unknown id: exit = 0, want nonzero")
	}
	_ = ts
}

// TestCLIDevicesForeignColumns: the human devices table gained FOREIGN
// and OCCUPIED header columns.
func TestCLIDevicesForeignColumns(t *testing.T) {
	newCLIFixture(t)

	out, code := runCapture(t, "devices")
	if code != 0 {
		t.Fatalf("devices exit = %d (stdout %q)", code, out)
	}
	for _, want := range []string{"FOREIGN", "OCCUPIED", "FENCED"} {
		if !strings.Contains(out, want) {
			t.Fatalf("devices table missing %q column:\n%s", want, out)
		}
	}
}

// TestCLIDeviceConfig: jobd device config <ext_id> --max-concurrent N
// --tags a,b succeeds and the config is visible via --json devices.
func TestCLIDeviceConfig(t *testing.T) {
	ts := newCLIFixture(t)

	out, code := runCapture(t, "device", "config", "h1:gpu0",
		"--max-concurrent", "3", "--tags", "fast,shared")
	if code != 0 {
		t.Fatalf("device config exit = %d, want 0 (stdout %q)", code, out)
	}
	if !strings.Contains(out, "configured") {
		t.Fatalf("device config output %q, want confirmation", out)
	}

	resp, err := http.Get(ts.URL + "/v1/devices")
	if err != nil {
		t.Fatalf("GET /v1/devices: %v", err)
	}
	defer resp.Body.Close()
	var devs []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&devs); err != nil {
		t.Fatalf("decode devices: %v", err)
	}
	checked := false
	for _, d := range devs {
		if d["ext_id"] != "h1:gpu0" {
			continue
		}
		checked = true
		if d["max_concurrent"] != float64(3) {
			t.Fatalf("max_concurrent = %v, want 3", d["max_concurrent"])
		}
		tags, _ := d["tags"].([]any)
		if len(tags) != 2 || tags[0] != "fast" {
			t.Fatalf("tags = %v, want [fast shared]", d["tags"])
		}
	}
	if !checked {
		t.Fatalf("h1:gpu0 not in devices %v", devs)
	}

	// Unknown device: 404 -> nonzero exit.
	if _, code = runCapture(t, "device", "config", "h1:nope", "--max-concurrent", "2"); code == 0 {
		t.Fatalf("device config unknown ext id: exit = 0, want nonzero")
	}
}

// TestCLILeaseExpiresIn: lease acquire --expires-in 5m produces a lease
// whose response/stored state carries expires_at.
func TestCLILeaseExpiresIn(t *testing.T) {
	newCLIFixture(t)

	out, code := runCapture(t, "lease", "acquire", "--holder", "wd-cli",
		"--devices", "h1:gpu0", "--expires-in", "5m", "--json")
	if code != 0 {
		t.Fatalf("lease acquire exit = %d (stdout %q)", code, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
		t.Fatalf("lease --json output not JSON %q: %v", out, err)
	}
	if exp, ok := m["expires_at"].(float64); !ok || exp <= 0 {
		t.Fatalf("expires_at = %v, want positive unix ts", m["expires_at"])
	}
}

// TestCLIMcpWired (audit #14): `jobd mcp` is no longer the not-built
// placeholder. With JOBD_URL unset, RunStdio's own env error surfaces
// (exit nonzero, no "not built" text); with JOBD_URL set and stdin at
// EOF, the server starts and exits cleanly (0).
func TestCLIMcpWired(t *testing.T) {
	oldStdin := os.Stdin
	t.Cleanup(func() { os.Stdin = oldStdin })

	// Unset JOBD_URL: RunStdio errors before reading stdin.
	t.Setenv("JOBD_URL", "")
	out, code := runCapture(t, "mcp")
	if code == 0 {
		t.Fatalf("mcp without JOBD_URL: exit = 0, want nonzero")
	}
	if strings.Contains(out, "not built") {
		t.Fatalf("mcp still prints the placeholder: %q", out)
	}
	if !strings.Contains(out, "JOBD_URL") {
		t.Fatalf("mcp without JOBD_URL: no env error text: %q", out)
	}

	// Set JOBD_URL + EOF stdin: the stdio loop starts, reads nothing,
	// exits 0.
	ts := newCLIFixture(t)
	t.Setenv("JOBD_URL", ts.URL)
	empty, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open /dev/null: %v", err)
	}
	os.Stdin = empty
	out, code = runCapture(t, "mcp")
	_ = empty.Close()
	if code != 0 {
		t.Fatalf("mcp with JOBD_URL + EOF stdin: exit = %d, want 0 (stdout %q)", code, out)
	}
}
