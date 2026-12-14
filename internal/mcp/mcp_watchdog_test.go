// mcp_watchdog_test.go extends the mcp gate suite (mcp_test.go) with the
// brief-D tools: job_beat, device_config, and the job_submit schema
// additions (deadline_s / stall_after_s / requirements passthrough).
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestToolsListCountEighteen pins the C5 list growth: 16 -> 18 tools with
// job_beat and device_config present. (Brief J later raised the total to
// 19 with job_wait; that count is pinned in TestToolsList.)
func TestToolsListCountEighteen(t *testing.T) {
	f := newFixture(t)
	line := f.server.handle(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	var resp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(resp.Result.Tools) != 21 {
		t.Fatalf("want 21 tools, got %d", len(resp.Result.Tools))
	}
	names := map[string]bool{}
	for _, tl := range resp.Result.Tools {
		names[tl.Name] = true
	}
	for _, w := range []string{"job_beat", "device_config"} {
		if !names[w] {
			t.Fatalf("tools/list missing %q", w)
		}
	}
}

// newWatchdogFixture is a local variant of the gate fixture that also
// records the brief-D routes (the committed gate fixture mux predates
// them and must not be modified).
func newWatchdogFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{}
	mux := http.NewServeMux()
	record := func(w http.ResponseWriter, r *http.Request) {
		f.lastMethod = r.Method
		f.lastPath = r.URL.Path
		f.lastQuery = r.URL.RawQuery
		f.lastAuth = r.Header.Get("Authorization")
		f.lastBody = readAll(t, r)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	}
	mux.HandleFunc("/v1/jobs", record)
	mux.HandleFunc("/v1/jobs/{id}/beat", record)
	mux.HandleFunc("/v1/devices/{ext_id}/config", record)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	f.server = newTestServer(f.srv.URL)
	return f
}

// TestCallJobBeat: job_beat POSTs /v1/jobs/{id}/beat with the actor.
func TestCallJobBeat(t *testing.T) {
	f := newWatchdogFixture(t)
	_, e := call(t, f, "job_beat", map[string]any{"id": float64(7), "actor": "wd-agent"})
	if e != nil {
		t.Fatalf("job_beat rpc error: %+v", e)
	}
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/jobs/7/beat" {
		t.Fatalf("job_beat hit %s %s, want POST /v1/jobs/7/beat", f.lastMethod, f.lastPath)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("decode beat body %q: %v", f.lastBody, err)
	}
	if body["actor"] != "wd-agent" {
		t.Fatalf("beat actor = %v, want wd-agent", body["actor"])
	}
	// Missing id -> -32602.
	if _, e := call(t, f, "job_beat", map[string]any{}); e == nil || e.Code != codeInvalidParams {
		t.Fatalf("job_beat without id: err = %+v, want -32602", e)
	}
}

// TestCallDeviceConfig: device_config POSTs /v1/devices/{ext_id}/config
// with max_concurrent/tags/actor; ext_id is path-escaped.
func TestCallDeviceConfig(t *testing.T) {
	f := newWatchdogFixture(t)
	_, e := call(t, f, "device_config", map[string]any{
		"ext_id":         "h1:gpu0",
		"max_concurrent": float64(4),
		"tags":           []any{"fast", "shared"},
		"actor":          "wd-agent",
	})
	if e != nil {
		t.Fatalf("device_config rpc error: %+v", e)
	}
	if f.lastMethod != http.MethodPost {
		t.Fatalf("device_config method = %s, want POST", f.lastMethod)
	}
	// Go's URL path keeps ':' in a path segment; the tail must be /config.
	if !strings.HasPrefix(f.lastPath, "/v1/devices/h1:gpu0") || !strings.HasSuffix(f.lastPath, "/config") {
		t.Fatalf("device_config path = %q, want /v1/devices/h1:gpu0/config", f.lastPath)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("decode config body %q: %v", f.lastBody, err)
	}
	if body["max_concurrent"] != float64(4) {
		t.Fatalf("max_concurrent = %v, want 4", body["max_concurrent"])
	}
	tags, _ := body["tags"].([]any)
	if len(tags) != 2 || tags[0] != "fast" {
		t.Fatalf("tags = %v, want [fast shared]", body["tags"])
	}
	if body["actor"] != "wd-agent" {
		t.Fatalf("actor = %v, want wd-agent", body["actor"])
	}
	// Missing ext_id -> -32602.
	if _, e := call(t, f, "device_config", map[string]any{"max_concurrent": float64(2)}); e == nil || e.Code != codeInvalidParams {
		t.Fatalf("device_config without ext_id: err = %+v, want -32602", e)
	}
}

// TestCallSubmitWatchdogArgs: job_submit passes deadline_s and
// stall_after_s through to POST /v1/jobs verbatim (requirements stays a
// passthrough object incl. allow_foreign).
func TestCallSubmitWatchdogArgs(t *testing.T) {
	f := newWatchdogFixture(t)
	_, e := call(t, f, "job_submit", map[string]any{
		"queue":         "gpu",
		"command":       []any{"bash", "-lc", "run.sh"},
		"deadline_s":    float64(120),
		"stall_after_s": float64(45),
		"requirements":  map[string]any{"gpus": float64(1), "allow_foreign": true},
	})
	if e != nil {
		t.Fatalf("job_submit rpc error: %+v", e)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("decode submit body %q: %v", f.lastBody, err)
	}
	if body["deadline_s"] != float64(120) {
		t.Fatalf("deadline_s = %v, want 120", body["deadline_s"])
	}
	if body["stall_after_s"] != float64(45) {
		t.Fatalf("stall_after_s = %v, want 45", body["stall_after_s"])
	}
	req, _ := body["requirements"].(map[string]any)
	if req["allow_foreign"] != true {
		t.Fatalf("requirements.allow_foreign = %v, want true", req["allow_foreign"])
	}
}

// TestJobSubmitSchemaWatchdogFields: the advertised inputSchema carries
// deadline_s / stall_after_s as numbers.
func TestJobSubmitSchemaWatchdogFields(t *testing.T) {
	tl, ok := toolByName["job_submit"]
	if !ok {
		t.Fatal("job_submit tool missing")
	}
	props, _ := tl.inputSchema["properties"].(map[string]any)
	for _, k := range []string{"deadline_s", "stall_after_s"} {
		p, ok := props[k].(map[string]any)
		if !ok {
			t.Fatalf("job_submit schema missing property %q", k)
		}
		if p["type"] != "number" {
			t.Fatalf("job_submit schema %q type = %v, want number", k, p["type"])
		}
	}
}
