// Package mcp implements the MCP stdio front-end: a JSON-RPC 2.0 server
// over newline-delimited JSON on stdin/stdout, exposing the 21 C5 tools
// as thin proxies over the broker HTTP API (docs/api.md). It has no
// store/scheduler imports - HTTP client only.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// protocolVersion is the MCP protocol version spoken by this server.
const protocolVersion = "2024-11-05"

// JSON-RPC 2.0 error codes used here.
const (
	codeParseError     = -32700
	codeInvalidParams  = -32602
	codeMethodNotFound = -32601
)

// mcpServer is one MCP front-end bound to a broker base URL.
type mcpServer struct {
	baseURL string
	token   string
	client  *http.Client
}

// newServer builds a server for the given broker base URL.
func newServer(baseURL string) *mcpServer {
	return &mcpServer{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  http.DefaultClient,
	}
}

// newTestServer is the internal test seam: a server aimed at a fixture
// broker (httptest) so tests need no real listener beyond the fixture.
func newTestServer(baseURL string) *mcpServer {
	return newServer(baseURL)
}

// RunStdio reads JOBD_URL (required) and JOBD_TOKEN (optional Bearer)
// from the environment, then serves MCP over stdin/stdout until ctx is
// done or stdin hits EOF. A missing JOBD_URL is an error before any
// stdin read.
func RunStdio(ctx context.Context) error {
	base := os.Getenv("JOBD_URL")
	if strings.TrimSpace(base) == "" {
		return fmt.Errorf("JOBD_URL is required")
	}
	s := newServer(base)
	s.token = os.Getenv("JOBD_TOKEN")
	return s.serve(ctx, os.Stdin, os.Stdout)
}

// ------------------------------------------------------------- JSON-RPC

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// encodeResp renders one response object as a JSON line (no newline).
func encodeResp(id json.RawMessage, result any, rpcErr *rpcError) []byte {
	b, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
		Error:   rpcErr,
	})
	if err != nil {
		b = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"encode response"}}`)
	}
	return b
}

// invalidParamsError marks a tools/call arguments problem -> -32602.
type invalidParamsError struct{ msg string }

func (e *invalidParamsError) Error() string { return e.msg }

func invalidParamsf(format string, a ...any) error {
	return &invalidParamsError{msg: fmt.Sprintf(format, a...)}
}

// toolError is a non-2xx broker reply; MCP reports tool execution
// failures in the result (isError), not as JSON-RPC errors.
type toolError struct {
	status int
	body   string
}

func (e *toolError) Error() string {
	return fmt.Sprintf("broker returned %d: %s", e.status, e.body)
}

// textResult wraps a payload as MCP text content.
func textResult(text string, isError bool) map[string]any {
	r := map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
	}
	if isError {
		r["isError"] = true
	}
	return r
}

// handle processes one JSON-RPC line and returns the encoded response,
// or nil for notifications (no id) and parse errors carrying null id.
func (s *mcpServer) handle(ctx context.Context, line []byte) []byte {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return encodeResp(json.RawMessage("null"), nil,
			&rpcError{Code: codeParseError, Message: "parse error: " + err.Error()})
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return nil // notification: no response per JSON-RPC 2.0
	}
	switch req.Method {
	case "initialize":
		return encodeResp(req.ID, map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "gpu-jobd", "version": "1.0.0"},
		}, nil)
	case "tools/list":
		list := make([]map[string]any, 0, len(allTools))
		for _, t := range allTools {
			list = append(list, map[string]any{
				"name":        t.name,
				"description": t.description,
				"inputSchema": t.inputSchema,
			})
		}
		return encodeResp(req.ID, map[string]any{"tools": list}, nil)
	case "tools/call":
		return s.handleToolsCall(ctx, req.ID, req.Params)
	default:
		return encodeResp(req.ID, nil,
			&rpcError{Code: codeMethodNotFound, Message: "unknown method: " + req.Method})
	}
}

func (s *mcpServer) handleToolsCall(ctx context.Context, id json.RawMessage, params json.RawMessage) []byte {
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return encodeResp(id, nil, &rpcError{Code: codeInvalidParams,
			Message: "invalid params: " + err.Error()})
	}
	t, ok := toolByName[p.Name]
	if !ok {
		return encodeResp(id, nil, &rpcError{Code: codeInvalidParams,
			Message: "unknown tool: " + p.Name})
	}
	if p.Arguments == nil {
		p.Arguments = map[string]any{}
	}
	raw, err := t.handle(ctx, s, p.Arguments)
	if err != nil {
		if ip, isIP := err.(*invalidParamsError); isIP {
			return encodeResp(id, nil, &rpcError{Code: codeInvalidParams, Message: ip.msg})
		}
		return encodeResp(id, textResult(err.Error(), true), nil)
	}
	return encodeResp(id, textResult(string(raw), false), nil)
}

// ---------------------------------------------------------------- serve

// serve reads newline-delimited JSON-RPC requests from in and writes one
// response line per request to out, until ctx is done or in is exhausted.
func (s *mcpServer) serve(ctx context.Context, in io.Reader, out io.Writer) error {
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()

	w := bufio.NewWriter(out)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			resp := s.handle(ctx, []byte(line))
			if resp != nil {
				if _, err := w.Write(resp); err != nil {
					return err
				}
				if err := w.WriteByte('\n'); err != nil {
					return err
				}
				if err := w.Flush(); err != nil {
					return err
				}
			}
		}
	}
}

// ----------------------------------------------------------------- HTTP

// do performs one broker request and returns the raw JSON body. Non-2xx
// replies come back as *toolError carrying the body.
func (s *mcpServer) do(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	// Issue #8: when this session carries an identity (env JOBD_ACTOR,
	// set per Hermes profile/launch so parallel sessions differ) and the
	// call body has no explicit actor, stamp it before marshaling. The
	// transport header below adds the channel suffix server-side.
	if a := os.Getenv("JOBD_ACTOR"); a != "" {
		if m, ok := body.(map[string]any); ok {
			if cur, _ := m["actor"].(string); cur == "" {
				m["actor"] = a
			}
		}
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	u := s.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, err
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	// Issue #8: transport identity for the broker audit log.
	req.Header.Set("X-Jobd-Transport", "mcp")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &toolError{status: resp.StatusCode, body: string(raw)}
	}
	return json.RawMessage(raw), nil
}

// ------------------------------------------------------------ arg tools

func argString(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", invalidParamsf("missing required argument %q", key)
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return "", invalidParamsf("argument %q must be a non-empty string", key)
	}
	return s, nil
}

func argStringOpt(args map[string]any, key string) string {
	if s, ok := args[key].(string); ok {
		return s
	}
	return ""
}

func argNumber(args map[string]any, key string) (float64, error) {
	v, ok := args[key]
	if !ok {
		return 0, invalidParamsf("missing required argument %q", key)
	}
	switch n := v.(type) {
	case float64:
		return n, nil
	case string:
		f, err := strconv.ParseFloat(n, 64)
		if err != nil {
			return 0, invalidParamsf("argument %q must be a number", key)
		}
		return f, nil
	default:
		return 0, invalidParamsf("argument %q must be a number", key)
	}
}

func argNumberOpt(args map[string]any, key string) (*float64, error) {
	if _, ok := args[key]; !ok {
		return nil, nil
	}
	f, err := argNumber(args, key)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func argSlice(args map[string]any, key string) ([]string, error) {
	v, ok := args[key]
	if !ok {
		return nil, invalidParamsf("missing required argument %q", key)
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, invalidParamsf("argument %q must be an array of strings", key)
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		s, ok := e.(string)
		if !ok {
			return nil, invalidParamsf("argument %q must be an array of strings", key)
		}
		out = append(out, s)
	}
	return out, nil
}

// argDurationOpt parses an optional positive number argument, falling
// back to def when absent. maxVal clamps (>0) or is ignored (0).
func argDurationOpt(args map[string]any, key string, def, maxVal float64) (float64, error) {
	if _, ok := args[key]; !ok {
		return def, nil
	}
	f, err := argNumber(args, key)
	if err != nil {
		return 0, err
	}
	if f <= 0 {
		return 0, invalidParamsf("argument %q must be a positive number", key)
	}
	if maxVal > 0 && f > maxVal {
		f = maxVal
	}
	return f, nil
}

// argID parses the common required numeric id argument.
func argID(args map[string]any) (int64, error) {
	f, err := argNumber(args, "id")
	if err != nil {
		return 0, err
	}
	if f <= 0 {
		return 0, invalidParamsf("argument %q must be a positive integer", "id")
	}
	return int64(f), nil
}

// -------------------------------------------------------------- schemas

// str is a string property; arr an array-of-strings property; num a
// number property.
func str() map[string]any { return map[string]any{"type": "string"} }
func num() map[string]any { return map[string]any{"type": "number"} }
func arr() map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
}
func obj() map[string]any   { return map[string]any{"type": "object"} }
func bool_() map[string]any { return map[string]any{"type": "boolean"} }

// enumStr is a string property constrained to the given values.
func enumStr(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}

// desc attaches a JSON-schema description to a property map in place.
func desc(prop map[string]any, text string) map[string]any {
	prop["description"] = text
	return prop
}

// schema builds an object inputSchema with the given properties and
// required keys.
func schema(props map[string]map[string]any, required ...string) map[string]any {
	p := make(map[string]any, len(props))
	for k, v := range props {
		p[k] = v
	}
	s := map[string]any{"type": "object", "properties": p}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// ---------------------------------------------------------------- tools

type tool struct {
	name        string
	description string
	inputSchema map[string]any
	handle      func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error)
}

var allTools = []tool{
	{
		name:        "job_submit",
		description: "Create a job. Arguments mirror the POST /v1/jobs body (snake_case). Put resource needs inside the \"requirements\" object (gpus/vram_each_mb/mem_mb/cpus/tags/host_pin/runtime/model/arch/allow_foreign; runtime is '' = any or one of cuda|rocm|none, exact-match against the device GPU runtime; model is a case-insensitive GPU model substring like '3090' or 'v100'; arch is a compute architecture like 'sm_86' or 'gfx1201'. Target GPUs by CAPABILITY (model/arch/runtime), never by ordinal device position — device keys are probe-order and renumber when hardware changes. Flat top-level copies of those keys are normalized into requirements but the broker logs it. A job with all-zero requirements on a non-cpu queue is rejected: state what you need (gpus/vram/mem/cpus/runtime/model/arch) or submit to the cpu queue; pass cpu_only:true to deliberately submit an unconstrained job to a non-cpu queue.",
		inputSchema: schema(map[string]map[string]any{
			"idempotency_key":  str(),
			"queue":            str(),
			"requirements":     obj(),
			"host_pin":         str(),
			"runtime":          desc(enumStr("cuda", "rocm", "none"), "require a GPU device runtime (exact-match against the probe's device runtime); omit for any (brief M)"),
			"model":            desc(str(), "require a GPU model substring, case-insensitive (e.g. '3090' matches 'NVIDIA GeForce RTX 3090'; 'v100' also matches a PG500-216 alias); omit for any (brief O capability targeting)"),
			"arch":             desc(str(), "require a compute architecture (e.g. sm_86, sm_70, gfx1201); matched against the device's derived architecture; unknown-model cards never match; omit for any (brief O)"),
			"command":          arr(),
			"est_duration_s":   num(),
			"deadline_s":       num(),
			"stall_after_s":    num(),
			"not_before":       num(),
			"depends_on":       num(),
			"may_preempt_tags": arr(),
			"priority":         str(),
			"submitter":        str(),
			"notify_url":       desc(str(), "webhook POSTed the terminal state. Default: the broker's JOBD_NOTIFY_URL fleet default; 'none' opts out of it; an explicit http(s) URL wins over both"),
			"cleanup_orphans":  desc(bool_(), "TERM/KILL the job's process group after exit. Default true; pass false explicitly to disable"),
			"foreign_policy":   desc(enumStr("block", "fit", "ignore"), "foreign occupancy policy. Default 'fit' when unset; 'block' refuses foreign-occupied cards; 'ignore' skips the check"),
			"fit_margin_mb":    num(),
			"cpu_only":         desc(bool_(), "deliberately permit an all-zero requirements submit on a non-cpu queue (validation-only, not stored on the job); the cpu queue does not need it"),
			"lint_override":    desc(bool_(), "accept the submit despite a CRITICAL submit lint: summed model-file size above requirements.vram_each_mb, or vram_each_mb above the usable idle free of every candidate card (idle free + VRAM released by running placements; foreign/unprobed cards abstain); validation-only, not stored on the job"),
			"actor":            str(),
		}, "queue", "command"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			for _, k := range []string{"queue", "command"} {
				if _, ok := args[k]; !ok {
					return nil, invalidParamsf("missing required argument %q", k)
				}
			}
			return s.do(ctx, http.MethodPost, "/v1/jobs", nil, args)
		},
	},
	{
		name:        "job_status",
		description: "Full job record including events.",
		inputSchema: schema(map[string]map[string]any{"id": num()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodGet, fmt.Sprintf("/v1/jobs/%d", id), nil, nil)
		},
	},
	{
		name:        "job_wait",
		description: "Block until a job reaches a terminal state (done, failed, canceled, preempted, timed_out), polling GET /v1/jobs/{id} every poll_s. On timeout returns the last observed non-terminal state with timed_out_wait: true (not an error).",
		inputSchema: schema(map[string]map[string]any{
			"id":        num(),
			"timeout_s": num(),
			"poll_s":    num(),
		}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			timeoutS, err := argDurationOpt(args, "timeout_s", defaultJobWaitTimeoutS, maxJobWaitTimeoutS)
			if err != nil {
				return nil, err
			}
			pollS, err := argDurationOpt(args, "poll_s", defaultJobWaitPollS, 0)
			if err != nil {
				return nil, err
			}
			return s.waitForJob(ctx, id,
				time.Duration(timeoutS*float64(time.Second)),
				time.Duration(pollS*float64(time.Second)))
		},
	},
	{
		name:        "job_list",
		description: "List jobs, optionally filtered by state and queue.",
		inputSchema: schema(map[string]map[string]any{"state": str(), "queue": str()}),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			q := url.Values{}
			if v := argStringOpt(args, "state"); v != "" {
				q.Set("state", v)
			}
			if v := argStringOpt(args, "queue"); v != "" {
				q.Set("queue", v)
			}
			return s.do(ctx, http.MethodGet, "/v1/jobs", q, nil)
		},
	},
	{
		name:        "job_estimate",
		description: "Queue position, blockers, projected start for a job.",
		inputSchema: schema(map[string]map[string]any{"id": num()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodGet, fmt.Sprintf("/v1/jobs/%d/estimate", id), nil, nil)
		},
	},
	{
		name:        "job_cancel",
		description: "Cancel a job (queued: removed; running: TERM then KILL).",
		inputSchema: schema(map[string]map[string]any{"id": num(), "actor": str()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			body := map[string]any{"actor": argStringOpt(args, "actor")}
			return s.do(ctx, http.MethodPost, fmt.Sprintf("/v1/jobs/%d/cancel", id), nil, body)
		},
	},
	{
		name:        "job_beat",
		description: "Record a progress heartbeat for a running job (watchdog stall input).",
		inputSchema: schema(map[string]map[string]any{"id": num(), "actor": str()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodPost, fmt.Sprintf("/v1/jobs/%d/beat", id), nil,
				map[string]any{"actor": argStringOpt(args, "actor")})
		},
	},
	{
		name:        "job_move",
		description: "Manually move a queued job to a queue position.",
		inputSchema: schema(map[string]map[string]any{"id": num(), "position": num(), "actor": str()}, "id", "position"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			pos, err := argNumber(args, "position")
			if err != nil {
				return nil, err
			}
			body := map[string]any{"position": pos, "actor": argStringOpt(args, "actor")}
			return s.do(ctx, http.MethodPost, fmt.Sprintf("/v1/jobs/%d/move", id), nil, body)
		},
	},
	{
		name:        "job_logs",
		description: "Fetch job log bytes from the given offset.",
		inputSchema: schema(map[string]map[string]any{"id": num(), "offset": num()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			q := url.Values{}
			if off, err := argNumberOpt(args, "offset"); err != nil {
				return nil, err
			} else if off != nil {
				q.Set("offset", strconv.FormatInt(int64(*off), 10))
			}
			return s.do(ctx, http.MethodGet, fmt.Sprintf("/v1/jobs/%d/logs", id), q, nil)
		},
	},
	{
		name:        "job_why_not_scheduled",
		description: "Why a job has not started (reason + detail).",
		inputSchema: schema(map[string]map[string]any{"id": num()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodGet, fmt.Sprintf("/v1/jobs/%d/why", id), nil, nil)
		},
	},
	{
		name:        "hosts",
		description: "List hosts with state and last probe.",
		inputSchema: schema(map[string]map[string]any{}),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			return s.do(ctx, http.MethodGet, "/v1/hosts", nil, nil)
		},
	},
	{
		name:        "devices",
		description: "List device inventory including foreign PID summary.",
		inputSchema: schema(map[string]map[string]any{}),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			return s.do(ctx, http.MethodGet, "/v1/devices", nil, nil)
		},
	},
	{
		name:        "device_config",
		description: "Update operator device config (max_concurrent, tags) by ext_id.",
		inputSchema: schema(map[string]map[string]any{
			"ext_id":         str(),
			"max_concurrent": num(),
			"tags":           arr(),
			"actor":          str(),
		}, "ext_id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			extID, err := argString(args, "ext_id")
			if err != nil {
				return nil, err
			}
			body := map[string]any{}
			if mc, err := argNumberOpt(args, "max_concurrent"); err != nil {
				return nil, err
			} else if mc != nil {
				body["max_concurrent"] = int64(*mc)
			}
			if _, has := args["tags"]; has {
				tags, err := argSlice(args, "tags")
				if err != nil {
					return nil, err
				}
				body["tags"] = tags
			}
			if actor := argStringOpt(args, "actor"); actor != "" {
				body["actor"] = actor
			}
			return s.do(ctx, http.MethodPost, "/v1/devices/"+url.PathEscape(extID)+"/config", nil, body)
		},
	},
	{
		name:        "lease_acquire",
		description: "Acquire a standalone device lease outside a job.",
		inputSchema: schema(map[string]map[string]any{
			"holder":     str(),
			"device_ids": arr(),
			"tags":       arr(),
			"actor":      str(),
		}, "holder", "device_ids"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			if _, err := argString(args, "holder"); err != nil {
				return nil, err
			}
			if _, err := argSlice(args, "device_ids"); err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodPost, "/v1/leases", nil, args)
		},
	},
	{
		name:        "lease_release",
		description: "Release a held lease.",
		inputSchema: schema(map[string]map[string]any{"id": num(), "actor": str()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodPost, fmt.Sprintf("/v1/leases/%d/release", id), nil,
				map[string]any{"actor": argStringOpt(args, "actor")})
		},
	},
	{
		name:        "lease_renew",
		description: "Keepalive - prevents idle expiry (stamps lease activity; leases idle past the broker's lease-idle window auto-expire).",
		inputSchema: schema(map[string]map[string]any{"id": num(), "actor": str()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodPost, fmt.Sprintf("/v1/leases/%d/renew", id), nil,
				map[string]any{"actor": argStringOpt(args, "actor")})
		},
	},
	{
		name:        "fence_set",
		description: "Set a fence blocking device admission; logged.",
		inputSchema: schema(map[string]map[string]any{
			"device_ids": arr(),
			"reason":     str(),
			"until":      num(),
			"actor":      str(),
		}, "device_ids", "reason"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			if _, err := argSlice(args, "device_ids"); err != nil {
				return nil, err
			}
			if _, err := argString(args, "reason"); err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodPost, "/v1/fences", nil, args)
		},
	},
	{
		name:        "fence_clear",
		description: "Clear an active fence.",
		inputSchema: schema(map[string]map[string]any{"id": num(), "actor": str()}, "id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			id, err := argID(args)
			if err != nil {
				return nil, err
			}
			return s.do(ctx, http.MethodPost, fmt.Sprintf("/v1/fences/%d/clear", id), nil,
				map[string]any{"actor": argStringOpt(args, "actor")})
		},
	},
	{
		name:        "fence_list",
		description: "List fences (active + cleared history). Optional state filter: active|cleared.",
		inputSchema: schema(map[string]map[string]any{"state": enumStr("active", "cleared")}),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			q := url.Values{}
			if v := argStringOpt(args, "state"); v != "" {
				q.Set("state", v)
			}
			return s.do(ctx, http.MethodGet, "/v1/fences", q, nil)
		},
	},
	{
		name:        "lease_list",
		description: "List leases incl. terminal states (held|released|revoked|expired). Optional state filter.",
		inputSchema: schema(map[string]map[string]any{"state": enumStr("held", "released", "revoked", "expired")}),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			q := url.Values{}
			if v := argStringOpt(args, "state"); v != "" {
				q.Set("state", v)
			}
			return s.do(ctx, http.MethodGet, "/v1/leases", q, nil)
		},
	},
	{
		name:        "events",
		description: "Event log for an entity (entity_type + entity_id).",
		inputSchema: schema(map[string]map[string]any{"entity_type": str(), "entity_id": num()},
			"entity_type", "entity_id"),
		handle: func(ctx context.Context, s *mcpServer, args map[string]any) (json.RawMessage, error) {
			et, err := argString(args, "entity_type")
			if err != nil {
				return nil, err
			}
			eid, err := argNumber(args, "entity_id")
			if err != nil {
				return nil, err
			}
			q := url.Values{}
			q.Set("entity_type", et)
			q.Set("entity_id", strconv.FormatInt(int64(eid), 10))
			return s.do(ctx, http.MethodGet, "/v1/events", q, nil)
		},
	},
}

// toolByName indexes allTools by exact C5 tool name.
var toolByName = func() map[string]tool {
	m := make(map[string]tool, len(allTools))
	for _, t := range allTools {
		m[t.name] = t
	}
	return m
}()

// ------------------------------------------------------------- job_wait

// Job-wait defaults and clamps (seconds). timeout_s is capped at 3600;
// poll_s is floored at 1 so a mis-typed 0.001 cannot hammer the broker.
const (
	defaultJobWaitTimeoutS = 600
	maxJobWaitTimeoutS     = 3600
	defaultJobWaitPollS    = 3
	minJobWaitPollS        = 1
)

// terminalJobStates are the states that end a job_wait block (docs/data-model.md
// job.state).
var terminalJobStates = map[string]bool{
	"done":      true,
	"failed":    true,
	"canceled":  true,
	"preempted": true,
	"timed_out": true,
}

// waitForJob is client-side long-poll over the existing API: GET
// /v1/jobs/{id} every pollS until the job reports a terminal state, then
// return {state, exit_code}. On deadline expiry it returns the last
// observed non-terminal state with timed_out_wait: true - a normal
// result, not an error. Broker or transport failures during the poll are
// returned as tool errors. ctx cancellation aborts the loop.
func (s *mcpServer) waitForJob(ctx context.Context, id int64, timeout, poll time.Duration) (json.RawMessage, error) {
	if poll < time.Duration(minJobWaitPollS)*time.Second {
		poll = time.Duration(minJobWaitPollS) * time.Second
	}
	deadline := time.Now().Add(timeout)
	path := fmt.Sprintf("/v1/jobs/%d", id)
	for {
		raw, err := s.do(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return nil, err
		}
		var job struct {
			State    string   `json:"state"`
			ExitCode *float64 `json:"exit_code"`
		}
		if err := json.Unmarshal(raw, &job); err != nil {
			return nil, fmt.Errorf("decode job record: %w", err)
		}
		out := map[string]any{"id": id, "state": job.State}
		if terminalJobStates[job.State] {
			if job.ExitCode != nil {
				out["exit_code"] = *job.ExitCode
			}
			b, err := json.Marshal(out)
			if err != nil {
				return nil, fmt.Errorf("encode wait result: %w", err)
			}
			return b, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			out["timed_out_wait"] = true
			b, err := json.Marshal(out)
			if err != nil {
				return nil, fmt.Errorf("encode wait result: %w", err)
			}
			return b, nil
		}
		sleep := poll
		if sleep > remaining {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
