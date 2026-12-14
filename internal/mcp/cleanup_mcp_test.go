package mcp

// cleanup_mcp_test.go covers brief K (mcp half): job_submit advertises
// cleanup_orphans as a boolean schema property and passes the argument
// through to POST /v1/jobs verbatim, like deadline_s. The tool count must
// stay unchanged by this (this adds no tool; brief P later raised the
// total to 21 with fence_list/lease_list).

import (
	"encoding/json"
	"testing"
)

// TestJobSubmitSchemaCleanupOrphans: cleanup_orphans is a boolean property.
func TestJobSubmitSchemaCleanupOrphans(t *testing.T) {
	tl, ok := toolByName["job_submit"]
	if !ok {
		t.Fatal("job_submit tool missing")
	}
	props, _ := tl.inputSchema["properties"].(map[string]any)
	p, ok := props["cleanup_orphans"].(map[string]any)
	if !ok {
		t.Fatalf("job_submit schema missing property %q", "cleanup_orphans")
	}
	if p["type"] != "boolean" {
		t.Fatalf("cleanup_orphans type = %v, want boolean", p["type"])
	}
	// Not a required argument — the flag defaults false server-side.
	if req, _ := tl.inputSchema["required"].([]any); req != nil {
		for _, r := range req {
			if r == "cleanup_orphans" {
				t.Fatal("cleanup_orphans is required, want optional")
			}
		}
	}
}

// TestCallSubmitCleanupOrphansArg: the boolean rides through to the body.
func TestCallSubmitCleanupOrphansArg(t *testing.T) {
	f := newWatchdogFixture(t)
	_, e := call(t, f, "job_submit", map[string]any{
		"queue":           "gpu",
		"command":         []any{"bash", "-lc", "run.sh"},
		"cleanup_orphans": true,
	})
	if e != nil {
		t.Fatalf("job_submit rpc error: %+v", e)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("decode submit body %q: %v", f.lastBody, err)
	}
	if body["cleanup_orphans"] != true {
		t.Fatalf("cleanup_orphans = %v, want true", body["cleanup_orphans"])
	}
}
