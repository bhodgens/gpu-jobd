package mcp

// defaults_mcp_test.go covers brief R (mcp half, new file): the job_submit
// schema documents the new defaults (cleanup_orphans default true, notify
// fleet default + 'none' sentinel, foreign_policy fit default) and a
// submit WITHOUT the cleanup_orphans arg passes through untouched — the
// server applies the default.

import (
	"encoding/json"
	"strings"
	"testing"
)

func propDesc(t *testing.T, name string) string {
	t.Helper()
	tl, ok := toolByName["job_submit"]
	if !ok {
		t.Fatal("job_submit tool missing")
	}
	props, _ := tl.inputSchema["properties"].(map[string]any)
	p, ok := props[name].(map[string]any)
	if !ok {
		t.Fatalf("job_submit schema missing property %q", name)
	}
	d, _ := p["description"].(string)
	return d
}

func TestJobSubmitSchemaDocumentsDefaults(t *testing.T) {
	co := propDesc(t, "cleanup_orphans")
	if !strings.Contains(co, "Default true") || !strings.Contains(co, "false") {
		t.Fatalf("cleanup_orphans description %q must state default true + explicit-false disable", co)
	}
	nu := propDesc(t, "notify_url")
	if !strings.Contains(nu, "JOBD_NOTIFY_URL") || !strings.Contains(nu, "none") {
		t.Fatalf("notify_url description %q must document the fleet default + 'none' sentinel", nu)
	}
	fp := propDesc(t, "foreign_policy")
	if !strings.Contains(fp, "fit") || !strings.Contains(fp, "Default") {
		t.Fatalf("foreign_policy description %q must document the fit default", fp)
	}
}

func TestCallSubmitCleanupOrphansAbsentPassesThrough(t *testing.T) {
	f := newWatchdogFixture(t)
	_, e := call(t, f, "job_submit", map[string]any{
		"queue":   "gpu",
		"command": []any{"bash", "-lc", "run.sh"},
	})
	if e != nil {
		t.Fatalf("job_submit rpc error: %+v", e)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("decode submit body %q: %v", f.lastBody, err)
	}
	if _, present := body["cleanup_orphans"]; present {
		t.Fatalf("cleanup_orphans = %v present in body, want absent (server-side default)", body["cleanup_orphans"])
	}
}
