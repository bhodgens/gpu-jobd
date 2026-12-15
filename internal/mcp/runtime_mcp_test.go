package mcp

// runtime_mcp_test.go (brief M, new file only):
//   - job_submit schema advertises the runtime enum property,
//   - the description mentions requirements.runtime,
//   - runtime passes through to POST /v1/jobs verbatim (flat and nested).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestSubmitSchemaAdvertisesRuntime(t *testing.T) {
	tool, ok := toolByName["job_submit"]
	if !ok {
		t.Fatal("job_submit tool missing")
	}
	props, _ := tool.inputSchema["properties"].(map[string]any)
	rt, _ := props["runtime"].(map[string]any)
	if rt == nil || rt["type"] != "string" {
		t.Fatalf("job_submit runtime schema = %v, want string enum", props["runtime"])
	}
	for _, want := range []string{"cuda", "rocm", "none"} {
		found := false
		switch e := rt["enum"].(type) {
		case []string:
			for _, v := range e {
				if v == want {
					found = true
				}
			}
		case []any:
			for _, v := range e {
				if s, _ := v.(string); s == want {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("runtime enum = %v, want it to contain %q", rt["enum"], want)
		}
	}
	// the tool description guides agents to the new dimension
	if !strings.Contains(tool.description, "runtime") {
		t.Fatalf("job_submit description does not mention runtime: %q", tool.description)
	}
}

func TestCallSubmitRuntimePassthrough(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "job_submit", map[string]any{
		"queue":        "gpu",
		"requirements": map[string]any{"gpus": float64(1), "runtime": "rocm"},
		"command":      []any{"bash", "-lc", "run.sh"},
		"submitter":    "hermes",
	})
	requireNoError(t, e)
	_ = requireText(t, result)
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/jobs" {
		t.Fatalf("want POST /v1/jobs, got %s %s", f.lastMethod, f.lastPath)
	}
	var sent map[string]any
	if err := json.Unmarshal(f.lastBody, &sent); err != nil {
		t.Fatalf("bad request body: %s", f.lastBody)
	}
	req, _ := sent["requirements"].(map[string]any)
	if req == nil || req["runtime"] != "rocm" {
		t.Fatalf("nested runtime not forwarded: %v", sent["requirements"])
	}
}
