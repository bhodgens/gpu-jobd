// mcp_job_wait_test.go covers the brief-J job_wait tool: client-side
// long-poll over GET /v1/jobs/{id} with three paths — terminal fast
// return, timeout returning the last non-terminal state with
// timed_out_wait (not an error), and context cancellation.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// newWaitFixture builds a fixture broker whose /v1/jobs/{id} replies with
// bodyFn(hit): hit is the 1-based request count, letting tests flip the
// job state after N polls or keep it pinned non-terminal.
func newWaitFixture(t *testing.T, bodyFn func(hit int) string) *fixture {
	t.Helper()
	f := &fixture{}
	hits := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		hits++
		f.lastMethod = r.Method
		f.lastPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, bodyFn(hits))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.srv = srv
	f.server = newTestServer(srv.URL)
	return f
}

func waitResult(t *testing.T, f *fixture, args map[string]any) map[string]any {
	t.Helper()
	result, e := call(t, f, "job_wait", args)
	if e != nil {
		t.Fatalf("job_wait rpc error: %+v", e)
	}
	if result["isError"] == true {
		t.Fatalf("job_wait returned isError result: %v", requireText(t, result))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(requireText(t, result)), &out); err != nil {
		t.Fatalf("job_wait text is not JSON: %s", requireText(t, result))
	}
	return out
}

// TestCallJobWaitTerminal: a job already in a terminal state returns
// immediately with {state, exit_code}.
func TestCallJobWaitTerminal(t *testing.T) {
	f := newWaitFixture(t, func(int) string {
		return `{"id":7,"state":"done","exit_code":0}`
	})
	out := waitResult(t, f, map[string]any{"id": float64(7)})
	if out["state"] != "done" {
		t.Fatalf("state = %v, want done", out["state"])
	}
	if out["exit_code"] != float64(0) {
		t.Fatalf("exit_code = %v, want 0", out["exit_code"])
	}
	if _, ok := out["timed_out_wait"]; ok {
		t.Fatalf("terminal result must not carry timed_out_wait: %v", out)
	}
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/jobs/7" {
		t.Fatalf("wait hit %s %s, want GET /v1/jobs/7", f.lastMethod, f.lastPath)
	}
}

// TestCallJobWaitBecomesTerminal: queued on the first poll, failed on the
// second — the loop polls until terminal and reports the exit code.
func TestCallJobWaitBecomesTerminal(t *testing.T) {
	f := newWaitFixture(t, func(hit int) string {
		if hit == 1 {
			return `{"id":7,"state":"queued"}`
		}
		return `{"id":7,"state":"failed","exit_code":137}`
	})
	out := waitResult(t, f, map[string]any{"id": float64(7), "poll_s": float64(1)})
	if out["state"] != "failed" || out["exit_code"] != float64(137) {
		t.Fatalf("want failed/137, got %v", out)
	}
}

// TestCallJobWaitTimeout: the fixture job stays queued; a small timeout_s
// returns the last observed non-terminal state with timed_out_wait:true,
// as a normal (non-error) result.
func TestCallJobWaitTimeout(t *testing.T) {
	f := newWaitFixture(t, func(int) string {
		return `{"id":7,"state":"queued"}`
	})
	start := time.Now()
	out := waitResult(t, f, map[string]any{
		"id":        float64(7),
		"timeout_s": float64(2),
		"poll_s":    float64(1),
	})
	if el := time.Since(start); el < 2*time.Second || el > 5*time.Second {
		t.Fatalf("timeout path took %v, want ~2s", el)
	}
	if out["state"] != "queued" {
		t.Fatalf("state = %v, want queued", out["state"])
	}
	if out["timed_out_wait"] != true {
		t.Fatalf("timed_out_wait = %v, want true", out["timed_out_wait"])
	}
	if _, ok := out["exit_code"]; ok {
		t.Fatalf("non-terminal result should not carry exit_code: %v", out)
	}
}

// TestCallJobWaitCtxCancel: cancelling the caller's context aborts the
// poll loop; the tool reports the cancellation as an isError result
// rather than hanging until timeout_s.
func TestCallJobWaitCtxCancel(t *testing.T) {
	f := newWaitFixture(t, func(int) string {
		return `{"id":7,"state":"running"}`
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	params, _ := json.Marshal(map[string]any{
		"name":      "job_wait",
		"arguments": map[string]any{"id": float64(7), "timeout_s": float64(600), "poll_s": float64(1)},
	})
	start := time.Now()
	line := f.server.handle(ctx,
		[]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":%s}`, params)))
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("cancel took %v, want prompt exit", el)
	}
	var resp struct {
		Result map[string]any `json:"result"`
		Error  *rpcError      `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("want isError result, got rpc error %+v", resp.Error)
	}
	if resp.Result["isError"] != true {
		t.Fatalf("cancelled wait should surface isError: %v", resp.Result)
	}
}

// TestJobWaitArgValidation: missing/non-positive id and non-positive or
// wildly over-max numeric options are rejected with -32602 (timeout_s is
// clamped to the max, not rejected; poll_s <= 0 is rejected).
func TestJobWaitArgValidation(t *testing.T) {
	f := newWaitFixture(t, func(int) string { return `{}` })
	cases := []struct {
		name string
		args map[string]any
	}{
		{"missing id", map[string]any{}},
		{"zero id", map[string]any{"id": float64(0)}},
		{"zero poll", map[string]any{"id": float64(7), "poll_s": float64(0)}},
		{"negative timeout", map[string]any{"id": float64(7), "timeout_s": float64(-5)}},
	}
	for _, tc := range cases {
		_, e := call(t, f, "job_wait", tc.args)
		if e == nil || e.Code != codeInvalidParams {
			t.Errorf("%s: err = %+v, want -32602", tc.name, e)
		}
	}
	// Over-max timeout_s is clamped to the cap, not an error: with a
	// terminal fixture the call returns instantly regardless.
	f2 := newWaitFixture(t, func(int) string { return `{"id":7,"state":"canceled"}` })
	out := waitResult(t, f2, map[string]any{"id": float64(7), "timeout_s": float64(99999)})
	if out["state"] != "canceled" {
		t.Fatalf("clamped wait state = %v, want canceled", out["state"])
	}
}

// TestJobWaitSchema pins the advertised inputSchema: id required,
// timeout_s/poll_s optional numbers.
func TestJobWaitSchema(t *testing.T) {
	tl, ok := toolByName["job_wait"]
	if !ok {
		t.Fatal("job_wait tool missing")
	}
	props, _ := tl.inputSchema["properties"].(map[string]any)
	for _, k := range []string{"id", "timeout_s", "poll_s"} {
		p, ok := props[k].(map[string]any)
		if !ok || p["type"] != "number" {
			t.Fatalf("job_wait schema property %q = %v, want number", k, props[k])
		}
	}
	req, _ := tl.inputSchema["required"].([]string)
	if len(req) != 1 || req[0] != "id" {
		t.Fatalf("job_wait required = %v, want [id]", tl.inputSchema["required"])
	}
}
