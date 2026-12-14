package cli_test

// cleanup_cli_test.go covers brief K (cli half) as amended by brief R
// (2026-12-14): `jobd submit --cleanup-orphans` keeps working (explicit
// true, redundant with the new server-side default), `--no-cleanup-orphans`
// sends an explicit false (the opt-out), and a bare submit omits the field
// so the server defaults cleanup_orphans to true.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestCLISubmitCleanupOrphansFlag(t *testing.T) {
	ts := newCLIFixture(t)

	_, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--cleanup-orphans",
		"--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit --cleanup-orphans exit = %d, want 0", code)
	}
	// The most recent job in the store must carry the flag.
	resp, err := http.Get(fmt.Sprintf("%s/v1/jobs?state=queued", ts.URL))
	if err != nil {
		t.Fatalf("GET /v1/jobs: %v", err)
	}
	defer resp.Body.Close()
	var items []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		t.Fatalf("decode job list: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("job list len = %d, want 1", len(items))
	}
	if items[0]["cleanup_orphans"] != true {
		t.Fatalf("cleanup_orphans = %v, want true", items[0]["cleanup_orphans"])
	}

	// No flag -> server-side default true (brief R changed this from false).
	_, code = runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit (no flag) exit = %d, want 0", code)
	}
	resp, err = http.Get(fmt.Sprintf("%s/v1/jobs?state=queued", ts.URL))
	if err != nil {
		t.Fatalf("GET /v1/jobs (2nd): %v", err)
	}
	defer resp.Body.Close()
	items = nil
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		t.Fatalf("decode job list (2nd): %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("job list len = %d, want 2", len(items))
	}
	for _, it := range items {
		if it["cleanup_orphans"] != true {
			t.Fatalf("bare submit: cleanup_orphans = %v, want true (default)", it["cleanup_orphans"])
		}
	}

	// --no-cleanup-orphans -> explicit false (opt-out).
	_, code = runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--no-cleanup-orphans",
		"--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit --no-cleanup-orphans exit = %d, want 0", code)
	}
	resp, err = http.Get(fmt.Sprintf("%s/v1/jobs?state=queued", ts.URL))
	if err != nil {
		t.Fatalf("GET /v1/jobs (3rd): %v", err)
	}
	defer resp.Body.Close()
	items = nil
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		t.Fatalf("decode job list (3rd): %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("job list len = %d, want 3", len(items))
	}
	var off map[string]any
	for _, it := range items {
		if it["cleanup_orphans"] == false {
			off = it
		}
	}
	if off == nil {
		t.Fatalf("--no-cleanup-orphans: no job reports cleanup_orphans = false in %v", items)
	}
}
