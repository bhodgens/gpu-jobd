package mcp

// capability_mcp_test.go (brief O, new file only):
//   - job_submit schema advertises the model + arch string properties
//     with capability guidance,
//   - the description teaches capability-first targeting (no ordinal
//     device pinning) and mentions model/arch,
//   - model/arch pass through to POST /v1/jobs verbatim.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestSubmitSchemaAdvertisesCapability(t *testing.T) {
	tool, ok := toolByName["job_submit"]
	if !ok {
		t.Fatal("job_submit tool missing")
	}
	props, _ := tool.inputSchema["properties"].(map[string]any)
	for _, name := range []string{"model", "arch"} {
		p, _ := props[name].(map[string]any)
		if p == nil || p["type"] != "string" {
			t.Fatalf("job_submit %s schema = %v, want string", name, props[name])
		}
		d, _ := p["description"].(string)
		if !strings.Contains(d, "brief O") {
			t.Fatalf("job_submit %s description = %q, want it to note brief O", name, d)
		}
	}
	// the tool description guides agents to capability targeting
	for _, want := range []string{"model", "arch", "CAPABILITY", "probe-order"} {
		if !strings.Contains(tool.description, want) {
			t.Fatalf("job_submit description missing %q guidance: %q", want, tool.description)
		}
	}
}

func TestCallSubmitCapabilityPassthrough(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "job_submit", map[string]any{
		"queue": "gpu",
		"requirements": map[string]any{
			"gpus":    float64(1),
			"model":   "v100",
			"arch":    "sm_70",
			"runtime": "cuda",
		},
		"command":   []any{"bash", "-lc", "run.sh"},
		"submitter": "hermes",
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
	if req == nil || req["model"] != "v100" || req["arch"] != "sm_70" {
		t.Fatalf("nested model/arch not forwarded: %v", sent["requirements"])
	}
}
