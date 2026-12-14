package cli_test

// cleanup_cli_test.go covers brief K (cli half): `jobd submit
// --cleanup-orphans` puts cleanup_orphans:true in the POST body, and the
// created job shows the flag through the HTTP API. Default (no flag)
// stays false.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestCLISubmitCleanupOrphansFlag(t *testing.T) {
	ts := newCLIFixture(t)

	_, code := runCapture(t, "submit", "--queue", "gpu", "--cleanup-orphans",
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

	// No flag -> false.
	_, code = runCapture(t, "submit", "--queue", "gpu", "--json", "--", "true")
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
	off := items[0]
	if on, ok := items[0]["cleanup_orphans"].(bool); ok && on {
		off = items[1]
	}
	if off["cleanup_orphans"] != false {
		t.Fatalf("default submit: cleanup_orphans = %v, want false", off["cleanup_orphans"])
	}
}
