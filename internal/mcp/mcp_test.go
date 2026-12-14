package mcp

// mcp_test.go - package mcp tests: uses the newTestServer seam against a
// static httptest broker fixture (no store dependency).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------- fixture

// fixture captures the last broker request (method, path, query, auth)
// and answers with a static body.
type fixture struct {
	srv    *httptest.Server
	server *mcpServer

	lastMethod string
	lastPath   string
	lastQuery  string
	lastAuth   string
	lastBody   []byte
}

// newFixture spins up a static /v1 broker fixture. Each handler records
// the request then replies 200 with its canned body.
func newFixture(t *testing.T) *fixture {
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
		fmt.Fprint(w, staticBody(r.URL.Path))
	}

	for _, p := range []string{
		"/v1/jobs", "/v1/jobs/{id}", "/v1/jobs/{id}/estimate",
		"/v1/jobs/{id}/cancel", "/v1/jobs/{id}/move",
		"/v1/jobs/{id}/logs", "/v1/jobs/{id}/why",
		"/v1/events", "/v1/hosts", "/v1/devices",
		"/v1/leases", "/v1/leases/{id}/release", "/v1/leases/{id}/renew",
		"/v1/fences", "/v1/fences/{id}/clear",
	} {
		mux.HandleFunc(p, record)
	}
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	f.server = newTestServer(f.srv.URL)
	return f
}

func readAll(t *testing.T, r *http.Request) []byte {
	t.Helper()
	buf := new(bytes.Buffer)
	if _, err := buf.ReadFrom(r.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return buf.Bytes()
}

// staticBody answers each path with a minimal valid JSON document.
func staticBody(path string) string {
	switch {
	case strings.HasPrefix(path, "/v1/jobs/7/why"):
		return `{"reason":"no_fit","detail":"needs 16000MB free on one gpu"}`
	case strings.HasPrefix(path, "/v1/jobs/7/estimate"):
		return `{"position":2,"queue_depth":3,"blockers":[{"job":7,"est_remaining_s":1800}],"projected_start":"2026-12-10T05:15:00Z"}`
	case strings.HasPrefix(path, "/v1/jobs/7/logs"):
		return `{"id":7,"offset":42,"data":"step 1 done\n"}`
	case path == "/v1/jobs":
		return `{"id":7,"idempotency_key":"k1","queue":"gpu","state":"queued","duplicate":false}`
	case strings.HasPrefix(path, "/v1/jobs/"):
		return `{"id":7,"state":"queued","events":[]}`
	case path == "/v1/events":
		return `[{"id":1,"entity_type":"job","entity_id":7,"kind":"submitted"}]`
	case path == "/v1/hosts":
		return `[{"id":1,"name":"gpu-box-1","state":"up"}]`
	case path == "/v1/devices":
		return `[{"id":1,"host_id":1,"ext_id":"gpu0","model":"V100","fenced":false}]`
	case path == "/v1/leases":
		return `{"id":3}`
	case strings.HasPrefix(path, "/v1/leases/"):
		return `{"id":3,"state":"released"}`
	case path == "/v1/fences":
		return `{"id":5}`
	case strings.HasPrefix(path, "/v1/fences/"):
		return `{"id":5,"state":"cleared"}`
	default:
		return `{}`
	}
}

// call invokes tools/call against the fixture and returns the result map.
func call(t *testing.T, f *fixture, tool string, args map[string]any) (map[string]any, *rpcError) {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"name": tool, "arguments": args})
	line := f.server.handle(context.Background(),
		[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":%s}`, params)))
	var resp struct {
		Result map[string]any `json:"result"`
		Error  *rpcError      `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal response %s: %v", line, err)
	}
	return resp.Result, resp.Error
}

func requireNoError(t *testing.T, e *rpcError) {
	t.Helper()
	if e != nil {
		t.Fatalf("unexpected rpc error: %+v", e)
	}
}

func requireText(t *testing.T, result map[string]any) string {
	t.Helper()
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("no content in result: %v", result)
	}
	first, ok := content[0].(map[string]any)
	if !ok || first["type"] != "text" {
		t.Fatalf("content[0] is not text: %v", content[0])
	}
	return first["text"].(string)
}

// ------------------------------------------------------------------ T1

func TestInitialize(t *testing.T) {
	f := newFixture(t)

	line := f.server.handle(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("initialize failed: %+v", resp.Error)
	}
	m, _ := resp.Result.(map[string]any)
	if m == nil {
		t.Fatalf("initialize result not an object: %v", resp.Result)
	}
	if _, ok := m["protocolVersion"].(string); !ok {
		t.Fatalf("missing protocolVersion: %v", m)
	}
	caps, _ := m["capabilities"].(map[string]any)
	if caps == nil {
		t.Fatalf("missing capabilities: %v", m)
	}
	if _, ok := caps["tools"]; !ok {
		t.Fatalf("missing capabilities.tools: %v", caps)
	}

	// Unknown method -> -32601.
	line = f.server.handle(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":2,"method":"bogus/method"}`))
	var bad rpcResponse
	if err := json.Unmarshal(line, &bad); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if bad.Error == nil || bad.Error.Code != -32601 {
		t.Fatalf("want -32601 for unknown method, got %+v", bad.Error)
	}

	// Parse error -> -32700.
	line = f.server.handle(context.Background(), []byte(`{not json`))
	var perr rpcResponse
	if err := json.Unmarshal(line, &perr); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if perr.Error == nil || perr.Error.Code != -32700 {
		t.Fatalf("want -32700 for parse error, got %+v", perr.Error)
	}
}

// ------------------------------------------------------------------ T2

func TestToolsList(t *testing.T) {
	f := newFixture(t)
	line := f.server.handle(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("tools/list failed: %+v", resp.Error)
	}
	m := resp.Result.(map[string]any)
	tools, _ := m["tools"].([]any)
	if len(tools) != 21 {
		t.Fatalf("want 21 tools, got %d", len(tools))
	}
	names := map[string]bool{}
	for _, tl := range tools {
		tm, _ := tl.(map[string]any)
		name, _ := tm["name"].(string)
		names[name] = true
		schema, ok := tm["inputSchema"].(map[string]any)
		if !ok {
			t.Fatalf("tool %s missing inputSchema object", name)
		}
		if schema["type"] != "object" {
			t.Fatalf("tool %s inputSchema.type != object", name)
		}
	}
	want := []string{
		"job_submit", "job_status", "job_list", "job_estimate",
		"job_cancel", "job_move", "job_logs", "job_why_not_scheduled",
		"hosts", "devices", "lease_acquire", "lease_release",
		"lease_renew", "fence_set", "fence_clear", "events",
		"job_beat", "device_config", "job_wait",
		"fence_list", "lease_list",
	}
	for _, w := range want {
		if !names[w] {
			t.Errorf("tools/list missing %q", w)
		}
	}
	if len(names) != 21 {
		t.Errorf("want 21 distinct tool names, got %d", len(names))
	}
}

// ------------------------------------------------------------------ T3

func TestCallSubmit(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "job_submit", map[string]any{
		"queue":          "gpu",
		"requirements":   map[string]any{"gpus": 1, "vram_each_mb": 16000},
		"command":        []any{"bash", "-lc", "run.sh"},
		"est_duration_s": 2700,
		"submitter":      "hermes",
	})
	requireNoError(t, e)
	text := requireText(t, result)
	var body map[string]any
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("text is not JSON: %s", text)
	}
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/jobs" {
		t.Fatalf("want POST /v1/jobs, got %s %s", f.lastMethod, f.lastPath)
	}
	var sent map[string]any
	if err := json.Unmarshal(f.lastBody, &sent); err != nil {
		t.Fatalf("bad request body: %s", f.lastBody)
	}
	if sent["queue"] != "gpu" {
		t.Errorf("queue not forwarded: %v", sent)
	}
	reqs, _ := sent["requirements"].(map[string]any)
	if reqs == nil || reqs["gpus"] != float64(1) {
		t.Errorf("requirements not forwarded: %v", sent)
	}
	cmd, _ := sent["command"].([]any)
	if len(cmd) != 3 || cmd[0] != "bash" {
		t.Errorf("command not forwarded: %v", sent["command"])
	}
	if sent["est_duration_s"] != float64(2700) {
		t.Errorf("est_duration_s not forwarded: %v", sent)
	}
}

func TestCallStatus(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "job_status", map[string]any{"id": 7})
	requireNoError(t, e)
	text := requireText(t, result)
	if !strings.Contains(text, `"state":"queued"`) {
		t.Errorf("status text wrong: %s", text)
	}
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/jobs/7" {
		t.Fatalf("want GET /v1/jobs/7, got %s %s", f.lastMethod, f.lastPath)
	}
}

func TestCallList(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "job_list", map[string]any{"state": "queued", "queue": "gpu"})
	requireNoError(t, e)
	_ = requireText(t, result)
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/jobs" {
		t.Fatalf("want GET /v1/jobs, got %s %s", f.lastMethod, f.lastPath)
	}
	if f.lastQuery == "" ||
		!strings.Contains(f.lastQuery, "state=queued") ||
		!strings.Contains(f.lastQuery, "queue=gpu") {
		t.Errorf("filters not forwarded: %q", f.lastQuery)
	}
}

func TestCallEstimate(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "job_estimate", map[string]any{"id": 7})
	requireNoError(t, e)
	text := requireText(t, result)
	var est map[string]any
	if err := json.Unmarshal([]byte(text), &est); err != nil {
		t.Fatalf("estimate not JSON: %s", text)
	}
	if est["position"] != float64(2) || est["queue_depth"] != float64(3) {
		t.Errorf("estimate body wrong: %v", est)
	}
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/jobs/7/estimate" {
		t.Fatalf("want GET /v1/jobs/7/estimate, got %s %s", f.lastMethod, f.lastPath)
	}
}

func TestCallCancelMoveLogs(t *testing.T) {
	f := newFixture(t)

	// cancel
	result, e := call(t, f, "job_cancel", map[string]any{"id": 7, "actor": "me"})
	requireNoError(t, e)
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/jobs/7/cancel" {
		t.Fatalf("cancel: want POST /v1/jobs/7/cancel, got %s %s", f.lastMethod, f.lastPath)
	}
	if !strings.Contains(string(f.lastBody), `"actor":"me"`) {
		t.Errorf("cancel actor not forwarded: %s", f.lastBody)
	}
	_ = requireText(t, result)

	// move
	_, e = call(t, f, "job_move", map[string]any{"id": 7, "position": 1})
	requireNoError(t, e)
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/jobs/7/move" {
		t.Fatalf("move: want POST /v1/jobs/7/move, got %s %s", f.lastMethod, f.lastPath)
	}
	if !strings.Contains(string(f.lastBody), `"position":1`) {
		t.Errorf("move position not forwarded: %s", f.lastBody)
	}

	// logs
	result, e = call(t, f, "job_logs", map[string]any{"id": 7, "offset": 10})
	requireNoError(t, e)
	text := requireText(t, result)
	if !strings.Contains(text, "step 1 done") {
		t.Errorf("log bytes missing from text: %s", text)
	}
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/jobs/7/logs" ||
		!strings.Contains(f.lastQuery, "offset=10") {
		t.Fatalf("logs: got %s %s?%s", f.lastMethod, f.lastPath, f.lastQuery)
	}
}

func TestCallWhy(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "job_why_not_scheduled", map[string]any{"id": 7})
	requireNoError(t, e)
	text := requireText(t, result)
	var why map[string]any
	if err := json.Unmarshal([]byte(text), &why); err != nil {
		t.Fatalf("why not JSON: %s", text)
	}
	if why["reason"] != "no_fit" {
		t.Errorf("want reason no_fit, got %v", why["reason"])
	}
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/jobs/7/why" {
		t.Fatalf("want GET /v1/jobs/7/why, got %s %s", f.lastMethod, f.lastPath)
	}
}

func TestCallHostsDevicesEvents(t *testing.T) {
	f := newFixture(t)

	result, e := call(t, f, "hosts", map[string]any{})
	requireNoError(t, e)
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/hosts" {
		t.Fatalf("hosts: got %s %s", f.lastMethod, f.lastPath)
	}
	_ = requireText(t, result)

	_, e = call(t, f, "devices", map[string]any{})
	requireNoError(t, e)
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/devices" {
		t.Fatalf("devices: got %s %s", f.lastMethod, f.lastPath)
	}

	result, e = call(t, f, "events", map[string]any{"entity_type": "job", "entity_id": 7})
	requireNoError(t, e)
	text := requireText(t, result)
	if !strings.Contains(text, `"kind":"submitted"`) {
		t.Errorf("events text wrong: %s", text)
	}
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/events" ||
		!strings.Contains(f.lastQuery, "entity_type=job") ||
		!strings.Contains(f.lastQuery, "entity_id=7") {
		t.Fatalf("events: got %s %s?%s", f.lastMethod, f.lastPath, f.lastQuery)
	}
}

func TestCallLease(t *testing.T) {
	f := newFixture(t)

	result, e := call(t, f, "lease_acquire", map[string]any{
		"holder":     "infer-server",
		"device_ids": []any{"gpu-box-1:gpu0"},
		"tags":       []any{"interruptible"},
	})
	requireNoError(t, e)
	text := requireText(t, result)
	if !strings.Contains(text, `"id":3`) {
		t.Errorf("lease_acquire text wrong: %s", text)
	}
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/leases" {
		t.Fatalf("lease_acquire: got %s %s", f.lastMethod, f.lastPath)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("bad body: %s", f.lastBody)
	}
	if body["holder"] != "infer-server" {
		t.Errorf("holder not forwarded: %v", body)
	}
	if ids, ok := body["device_ids"].([]any); !ok || len(ids) != 1 || ids[0] != "gpu-box-1:gpu0" {
		t.Errorf("device_ids not forwarded: %v", body)
	}

	_, e = call(t, f, "lease_release", map[string]any{"id": 3})
	requireNoError(t, e)
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/leases/3/release" {
		t.Fatalf("lease_release: got %s %s", f.lastMethod, f.lastPath)
	}

	_, e = call(t, f, "lease_renew", map[string]any{"id": 3})
	requireNoError(t, e)
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/leases/3/renew" {
		t.Fatalf("lease_renew: got %s %s", f.lastMethod, f.lastPath)
	}
}

func TestCallFence(t *testing.T) {
	f := newFixture(t)

	result, e := call(t, f, "fence_set", map[string]any{
		"device_ids": []any{"gpu-box-1:gpu0"},
		"reason":     "ws73 chain owns GPU0",
		"until":      1765400000,
	})
	requireNoError(t, e)
	text := requireText(t, result)
	if !strings.Contains(text, `"id":5`) {
		t.Errorf("fence_set text wrong: %s", text)
	}
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/fences" {
		t.Fatalf("fence_set: got %s %s", f.lastMethod, f.lastPath)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("bad body: %s", f.lastBody)
	}
	if body["reason"] != "ws73 chain owns GPU0" || body["until"] != float64(1765400000) {
		t.Errorf("fence body wrong: %v", body)
	}

	_, e = call(t, f, "fence_clear", map[string]any{"id": 5})
	requireNoError(t, e)
	if f.lastMethod != http.MethodPost || f.lastPath != "/v1/fences/5/clear" {
		t.Fatalf("fence_clear: got %s %s", f.lastMethod, f.lastPath)
	}
}

func TestCallInvalidParams(t *testing.T) {
	f := newFixture(t)

	// missing required id -> -32602
	_, e := call(t, f, "job_status", map[string]any{})
	if e == nil || e.Code != -32602 {
		t.Fatalf("want -32602 for missing id, got %+v", e)
	}
	// unknown tool -> -32602
	_, e = call(t, f, "no_such_tool", map[string]any{})
	if e == nil || e.Code != -32602 {
		t.Fatalf("want -32602 for unknown tool, got %+v", e)
	}
	// bad arguments (not an object) -> -32602
	line := f.server.handle(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hosts","arguments":"nope"}}`))
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("want -32602 for bad arguments, got %+v", resp.Error)
	}
}

func TestCallBrokerErrorIsResult(t *testing.T) {
	// Broker non-2xx -> tool execution failure surfaced as isError result,
	// not a JSON-RPC protocol error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()
	f := &fixture{server: newTestServer(srv.URL)}
	result, e := call(t, f, "job_status", map[string]any{"id": 99})
	requireNoError(t, e)
	if result["isError"] != true {
		t.Fatalf("want isError result on broker failure, got %v", result)
	}
	text := requireText(t, result)
	if !strings.Contains(text, "not found") {
		t.Errorf("error detail missing: %s", text)
	}
}

func TestBearerTokenForwarded(t *testing.T) {
	f := newFixture(t)
	f.server.token = "sekrit"
	_, e := call(t, f, "hosts", map[string]any{})
	requireNoError(t, e)
	if f.lastAuth != "Bearer sekrit" {
		t.Fatalf("want Bearer auth forwarded, got %q", f.lastAuth)
	}
}

// ------------------------------------------------------------------ T4

// TestStdio drives the full newline-delimited JSON-RPC loop over OS pipes
// against the httptest fixture, then checks ctx cancel exits cleanly.
func TestStdio(t *testing.T) {
	broker := newFixture(t)

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	srv := newTestServer(broker.srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.serve(ctx, stdinR, stdoutW) }()

	// Write initialize + tools/call job_submit as JSON lines.
	reqs := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"job_submit","arguments":{"queue":"gpu","command":["bash","-lc","run.sh"]}}}
`
	if _, err := stdinW.WriteString(reqs); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	reader := bufio.NewReader(stdoutR)
	readLine := func() (string, bool) {
		type lineResult struct {
			line string
			err  error
		}
		ch := make(chan lineResult, 1)
		go func() {
			l, err := reader.ReadString('\n')
			ch <- lineResult{l, err}
		}()
		select {
		case r := <-ch:
			return r.line, r.err == nil
		case <-time.After(deadline.Sub(time.Now())):
			return "", false
		}
	}

	l1, ok := readLine()
	if !ok {
		t.Fatal("no initialize response within deadline")
	}
	var initResp rpcResponse
	if err := json.Unmarshal([]byte(l1), &initResp); err != nil || initResp.Error != nil {
		t.Fatalf("bad initialize response: %s (%v)", l1, err)
	}

	l2, ok := readLine()
	if !ok {
		t.Fatal("no tools/call response within deadline")
	}
	var callResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(l2), &callResp); err != nil {
		t.Fatalf("bad tools/call response: %s (%v)", l2, err)
	}
	if len(callResp.Result.Content) == 0 || callResp.Result.Content[0].Type != "text" {
		t.Fatalf("tools/call result lacks text content: %s", l2)
	}
	if !strings.Contains(callResp.Result.Content[0].Text, `"id":7`) {
		t.Errorf("submit result unexpected: %s", callResp.Result.Content[0].Text)
	}

	// ctx cancel exits cleanly.
	stdinW.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil && err != context.Canceled {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not exit after ctx cancel")
	}
}

// TestStdioMissingEnv pins that RunStdio errors before reading stdin
// when JOBD_URL is unset.
func TestStdioMissingEnv(t *testing.T) {
	t.Setenv("JOBD_URL", "")
	err := RunStdio(context.Background())
	if err == nil || !strings.Contains(err.Error(), "JOBD_URL") {
		t.Fatalf("want JOBD_URL error, got %v", err)
	}
}

// TestRunStdioEnvEndToEnd runs the real RunStdio in a subprocess-free
// way via exec of `go test` is overkill; instead verify env plumbing by
// pointing RunStdio's env at the fixture using t.Setenv and a real pipe.
func TestRunStdioEnvEndToEnd(t *testing.T) {
	f := newFixture(t)
	t.Setenv("JOBD_URL", f.srv.URL)
	t.Setenv("JOBD_TOKEN", "tok-1")

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		// Redirect process-level stdio for the duration of the run.
		oldIn, oldOut := os.Stdin, os.Stdout
		os.Stdin, os.Stdout = stdinR, stdoutW
		defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()
		done <- RunStdio(ctx)
	}()

	if _, err := stdinW.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	reader := bufio.NewReader(stdoutR)
	ch := make(chan string, 1)
	go func() {
		l, _ := reader.ReadString('\n')
		ch <- l
	}()
	var line string
	select {
	case line = <-ch:
	case <-time.After(deadline.Sub(time.Now())):
		t.Fatal("no tools/list response within deadline")
	}
	var resp rpcResponse
	if err := json.Unmarshal([]byte(line), &resp); err != nil || resp.Error != nil {
		t.Fatalf("bad response: %s (%v)", line, err)
	}
	m := resp.Result.(map[string]any)
	if tools, ok := m["tools"].([]any); !ok || len(tools) != 21 {
		t.Fatalf("want 21 tools from RunStdio, got %v", m)
	}

	stdinW.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunStdio did not exit after cancel")
	}
}
