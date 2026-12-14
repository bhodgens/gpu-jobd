package mcp

// submit_shape_mcp_test.go covers brief S (mcp half, new file): the
// job_submit tool is a thin proxy, so
//   - flat top-level requirement args ride through to POST /v1/jobs
//     verbatim (the api lift handles them);
//   - a broker 400 (all-zero requirements on a non-cpu queue) surfaces
//     as an isError result carrying the same guidance sentence;
//   - cpu_only rides through as the bypass marker;
//   - the tool description advertises the cpu_only/zero-req rule and the
//     schema advertises the cpu_only property (description-only schema
//     stays permissive — CLI/HTTP share the endpoint).

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// newRealBrokerFixture points the MCP server at an actual api.Service
// stack (in-memory store + fake transport) instead of the static
// recorder, so brief S behavior is exercised end-to-end over HTTP.
func newRealBrokerFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tp := transport.NewFake()
	vram := int64(32768)
	tp.SetProbe("h1", transport.DeviceInventory{
		Devices:    []transport.DeviceReport{{Key: "gpu0", Model: "V100", Runtime: "cuda", VRAMTotalMB: &vram, VRAMFreeMB: &vram}},
		CPUCores:   16,
		MemTotalMB: 65536,
	}, nil)
	sched := scheduler.New(st, tp, scheduler.Options{ProbeIntervalS: 60, PollIntervalS: 1, GraceTermS: 1})
	if err := sched.RegisterHost(store.Host{Name: "h1", SSHTarget: "agent@h1", SSHPort: 22, ProbeIntervalS: 60}); err != nil {
		t.Fatalf("RegisterHost: %v", err)
	}
	svc := api.NewService(st, sched)
	ts := httptest.NewServer(api.NewServer(svc, "127.0.0.1:0").Handler)
	t.Cleanup(ts.Close)
	return &fixture{srv: ts, server: newTestServer(ts.URL)}
}

func TestCallSubmitFlatArgsReachBroker(t *testing.T) {
	// The MCP handler must pass flat keys through untouched — the api
	// lift (not the mcp layer) normalizes them.
	f := newWatchdogFixture(t)
	_, e := call(t, f, "job_submit", map[string]any{
		"queue":   "gpu",
		"command": []any{"true"},
		"gpus":    float64(1),
	})
	if e != nil {
		t.Fatalf("job_submit rpc error: %+v", e)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("decode submit body %q: %v", f.lastBody, err)
	}
	if body["gpus"] != float64(1) {
		t.Fatalf("flat gpus did not ride through: %v", body)
	}
	if _, has := body["requirements"]; has {
		t.Fatalf("mcp layer must not synthesize requirements (the api lift owns that): %v", body)
	}
}

func TestCallSubmitZeroReqsIsErrorWithGuidance(t *testing.T) {
	f := newRealBrokerFixture(t)
	result, e := call(t, f, "job_submit", map[string]any{
		"queue":   "gpu",
		"command": []any{"true"},
	})
	if e != nil {
		t.Fatalf("job_submit rpc error: %+v", e)
	}
	if result["isError"] != true {
		t.Fatalf("zero-req submit should be an isError result, got %v", result)
	}
	text := requireText(t, result)
	if !strings.Contains(text, api.ZeroRequirementsMessage) {
		t.Fatalf("isError text %q should carry the shared guidance sentence", text)
	}
}

func TestCallSubmitCpuOnlyPassesThrough(t *testing.T) {
	f := newRealBrokerFixture(t)
	result, e := call(t, f, "job_submit", map[string]any{
		"queue":    "gpu",
		"command":  []any{"true"},
		"cpu_only": true,
	})
	if e != nil {
		t.Fatalf("job_submit rpc error: %+v", e)
	}
	if result["isError"] == true {
		t.Fatalf("cpu_only submit should succeed, got isError: %s", requireText(t, result))
	}
}

func TestJobSubmitSchemaAndDescriptionCpuOnly(t *testing.T) {
	tl, ok := toolByName["job_submit"]
	if !ok {
		t.Fatal("job_submit tool missing")
	}
	props, _ := tl.inputSchema["properties"].(map[string]any)
	p, ok := props["cpu_only"].(map[string]any)
	if !ok {
		t.Fatalf("job_submit schema missing cpu_only property")
	}
	if p["type"] != "boolean" {
		t.Fatalf("cpu_only type = %v, want boolean", p["type"])
	}
	// Description must teach the rule so agents avoid the incident shape.
	if !strings.Contains(tl.description, "cpu_only") || !strings.Contains(tl.description, "requirements") {
		t.Fatalf("job_submit description %q should mention cpu_only bypass + requirements nesting", tl.description)
	}
	// Schema stays permissive: requirements remains OPTIONAL (brief S #2
	// — CLI/HTTP share the endpoint, no required 'requirements').
	if req, _ := tl.inputSchema["required"].([]any); req != nil {
		for _, r := range req {
			if r == "requirements" {
				t.Fatal("requirements became a required argument; brief S keeps the schema permissive")
			}
		}
	}
}
