package cli_test

// foreign_policy_cli_test.go covers brief P (cli half, new file only):
//   - jobd submit --foreign-policy fit --fit-margin 2g sends the fields
//     and the job view reflects them (g/m parsing via parseVRAM shapes),
//   - a bad --foreign-policy fails with exit 1 before the HTTP call,
//   - jobd fence list hits GET /v1/fences (table + --json passthrough),
//   - jobd lease list hits GET /v1/leases incl. terminal states.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestCLISubmitForeignPolicyFlags(t *testing.T) {
	ts := newCLIFixture(t)

	// (brief S edit: --gpus 1 — a bare zero-req gpu-queue submit exits 1
	// by design now; this test pins the foreign-policy flags.)
	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1",
		"--foreign-policy", "fit", "--fit-margin", "4g",
		"--json", "--", "true")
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
	if job["foreign_policy"] != "fit" {
		t.Fatalf("foreign_policy = %v, want fit", job["foreign_policy"])
	}
	if job["fit_margin_mb"] != float64(4096) { // 4g -> 4096 MB
		t.Fatalf("fit_margin_mb = %v, want 4096", job["fit_margin_mb"])
	}

	// bare MB form (brief S edit: --gpus 1, same reason as above)
	out, code = runCapture(t, "submit", "--queue", "gpu", "--gpus", "1",
		"--foreign-policy", "ignore", "--fit-margin", "2048m",
		"--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit ignore exit = %d, want 0 (stdout %q)", code, out)
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
		t.Fatalf("not JSON %q: %v", out, err)
	}
	resp, err = http.Get(fmt.Sprintf("%s/v1/jobs/%d", ts.URL, int64(m["id"].(float64))))
	if err != nil {
		t.Fatalf("GET job: %v", err)
	}
	defer resp.Body.Close()
	job = nil
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if job["foreign_policy"] != "ignore" || job["fit_margin_mb"] != float64(2048) {
		t.Fatalf("ignore job view = (%v, %v), want (ignore, 2048)",
			job["foreign_policy"], job["fit_margin_mb"])
	}
}

func TestCLISubmitBadForeignPolicy(t *testing.T) {
	_ = newCLIFixture(t)
	out, code := runCapture(t, "submit", "--foreign-policy", "bogus", "--", "true")
	if code == 0 {
		t.Fatalf("submit bad policy exit = %d, want nonzero (stdout %q)", code, out)
	}
	if !strings.Contains(out, "foreign-policy") {
		t.Fatalf("bad-policy output %q should name the flag", out)
	}
}

func TestCLIFenceList(t *testing.T) {
	_ = newCLIFixture(t)

	// set one fence via the CLI, then list it back (human table + --json)
	out, code := runCapture(t, "fence", "h1:gpu0", "--reason", "chain owns it", "--json")
	if code != 0 {
		t.Fatalf("fence set exit = %d (stdout %q)", code, out)
	}
	// clear a second one so history shows a cleared row too
	out, code = runCapture(t, "fence", "h1:gpu0", "--reason", "temp", "--json")
	if code != 0 {
		t.Fatalf("fence set 2 exit = %d (stdout %q)", code, out)
	}
	var fm map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &fm); err != nil {
		t.Fatalf("fence set output not JSON %q: %v", out, err)
	}
	fenceID := int64(fm["id"].(float64))
	out, code = runCapture(t, "fence", "clear", fmt.Sprint(fenceID), "--json")
	if code != 0 {
		t.Fatalf("fence clear exit = %d (stdout %q)", code, out)
	}

	out, code = runCapture(t, "fence", "list", "--json")
	if code != 0 {
		t.Fatalf("fence list exit = %d (stdout %q)", code, out)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil {
		t.Fatalf("fence list --json not an array %q: %v", out, err)
	}
	if len(rows) != 2 {
		t.Fatalf("fence list rows = %d, want 2 (active + cleared)", len(rows))
	}
	states := map[string]bool{}
	for _, r := range rows {
		states[fmt.Sprint(r["state"])] = true
	}
	if !states["active"] || !states["cleared"] {
		t.Fatalf("fence list states = %v, want active+cleared present", states)
	}

	// human table renders the header
	out, code = runCapture(t, "fence", "list")
	if code != 0 {
		t.Fatalf("fence list (table) exit = %d (stdout %q)", code, out)
	}
	if !strings.Contains(out, "REASON") || !strings.Contains(out, "chain owns it") {
		t.Fatalf("fence list table %q missing header/reason columns", out)
	}
}

func TestCLILeaseList(t *testing.T) {
	newCLIFixture(t)

	out, code := runCapture(t, "lease", "acquire", "--holder", "srv", "--devices", "d1", "--json")
	if code != 0 {
		t.Fatalf("lease acquire exit = %d (stdout %q)", code, out)
	}
	var am map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &am); err != nil {
		t.Fatalf("lease acquire output not JSON %q: %v", out, err)
	}
	leaseID := int64(am["id"].(float64))

	// list before release: one held row
	out, code = runCapture(t, "lease", "list", "--json")
	if code != 0 {
		t.Fatalf("lease list exit = %d (stdout %q)", code, out)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil {
		t.Fatalf("lease list --json not an array %q: %v", out, err)
	}
	if len(rows) != 1 || rows[0]["state"] != "held" {
		t.Fatalf("lease list rows = %v, want the single held lease", rows)
	}

	// release then list: terminal state still listed
	out, code = runCapture(t, "lease", "release", fmt.Sprint(leaseID), "--json")
	if code != 0 {
		t.Fatalf("lease release exit = %d (stdout %q)", code, out)
	}
	out, code = runCapture(t, "lease", "list", "--json")
	if code != 0 {
		t.Fatalf("lease list 2 exit = %d (stdout %q)", code, out)
	}
	rows = nil
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil {
		t.Fatalf("lease list 2 not an array %q: %v", out, err)
	}
	if len(rows) != 1 || rows[0]["state"] != "released" {
		t.Fatalf("lease list after release = %v, want the released row (all states)", rows)
	}

	// state filter
	out, code = runCapture(t, "lease", "list", "--state", "held", "--json")
	if code != 0 {
		t.Fatalf("lease list --state exit = %d (stdout %q)", code, out)
	}
	rows = nil
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil {
		t.Fatalf("filtered list not an array %q: %v", out, err)
	}
	if len(rows) != 0 {
		t.Fatalf("lease list --state held = %v, want empty after release", rows)
	}

	// human table header
	out, code = runCapture(t, "lease", "list")
	if code != 0 {
		t.Fatalf("lease list (table) exit = %d (stdout %q)", code, out)
	}
	if !strings.Contains(out, "HOLDER") || !strings.Contains(out, "srv") {
		t.Fatalf("lease list table %q missing header/holder", out)
	}
}
