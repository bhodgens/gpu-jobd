package mcp

// foreign_policy_mcp_test.go covers brief P (mcp half, new file only):
//   - tools/list grows 19 -> 21 with fence_list and lease_list present
//     (the pinned count assertions in the gate files were updated in the
//     sanctioned pattern),
//   - fence_list proxies GET /v1/fences (optional state filter),
//   - lease_list proxies GET /v1/leases (optional state filter),
//   - job_submit advertises foreign_policy (enum) + fit_margin_mb and
//     passes them through to POST /v1/jobs verbatim.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestToolsListTwentyOneWithFenceLeaseList(t *testing.T) {
	f := newFixture(t)
	line := f.server.handle(context.Background(),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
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
	schemas := map[string]map[string]any{}
	for _, tl := range tools {
		tm, _ := tl.(map[string]any)
		name, _ := tm["name"].(string)
		names[name] = true
		s, _ := tm["inputSchema"].(map[string]any)
		schemas[name] = s
	}
	for _, w := range []string{"fence_list", "lease_list"} {
		if !names[w] {
			t.Errorf("tools/list missing %q", w)
		}
	}
	// both take no required arguments (state filter is optional)
	for _, w := range []string{"fence_list", "lease_list"} {
		s := schemas[w]
		if s == nil {
			t.Fatalf("tool %s has no schema", w)
		}
		if req, ok := s["required"]; ok && len(req.([]any)) != 0 {
			t.Errorf("tool %s should have no required args, got %v", w, req)
		}
		props, _ := s["properties"].(map[string]any)
		if _, ok := props["state"]; !ok {
			t.Errorf("tool %s schema lacks the optional state property", w)
		}
	}
}

func TestCallFenceList(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "fence_list", nil)
	requireNoError(t, e)
	_ = requireText(t, result)
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/fences" {
		t.Fatalf("want GET /v1/fences, got %s %s", f.lastMethod, f.lastPath)
	}
	// state filter forwarded
	result, e = call(t, f, "fence_list", map[string]any{"state": "active"})
	requireNoError(t, e)
	_ = requireText(t, result)
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/fences" ||
		f.lastQuery != "state=active" {
		t.Fatalf("want GET /v1/fences?state=active, got %s %s?%s",
			f.lastMethod, f.lastPath, f.lastQuery)
	}
}

func TestCallLeaseList(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "lease_list", map[string]any{})
	requireNoError(t, e)
	_ = requireText(t, result)
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/leases" {
		t.Fatalf("want GET /v1/leases, got %s %s", f.lastMethod, f.lastPath)
	}
	result, e = call(t, f, "lease_list", map[string]any{"state": "held"})
	requireNoError(t, e)
	_ = requireText(t, result)
	if f.lastMethod != http.MethodGet || f.lastPath != "/v1/leases" ||
		f.lastQuery != "state=held" {
		t.Fatalf("want GET /v1/leases?state=held, got %s %s?%s",
			f.lastMethod, f.lastPath, f.lastQuery)
	}
}

func TestCallSubmitForeignPolicyPassthrough(t *testing.T) {
	f := newFixture(t)
	result, e := call(t, f, "job_submit", map[string]any{
		"queue":          "gpu",
		"requirements":   map[string]any{"gpus": float64(1), "vram_each_mb": float64(16000)},
		"command":        []any{"bash", "-lc", "run.sh"},
		"submitter":      "hermes",
		"foreign_policy": "fit",
		"fit_margin_mb":  float64(4096),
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
	if sent["foreign_policy"] != "fit" {
		t.Errorf("foreign_policy not forwarded: %v", sent["foreign_policy"])
	}
	if sent["fit_margin_mb"] != float64(4096) {
		t.Errorf("fit_margin_mb not forwarded: %v", sent["fit_margin_mb"])
	}
}

func TestSubmitSchemaAdvertisesForeignPolicy(t *testing.T) {
	tool, ok := toolByName["job_submit"]
	if !ok {
		t.Fatal("job_submit tool missing")
	}
	props, _ := tool.inputSchema["properties"].(map[string]any)
	fp, _ := props["foreign_policy"].(map[string]any)
	if fp == nil || fp["type"] != "string" {
		t.Fatalf("job_submit foreign_policy schema = %v, want string enum", props["foreign_policy"])
	}
	enum, _ := fp["enum"].([]string)
	if len(enum) != 3 || enum[0] != "block" || enum[1] != "fit" || enum[2] != "ignore" {
		t.Fatalf("foreign_policy enum = %v, want [block fit ignore]", fp["enum"])
	}
	if fm, _ := props["fit_margin_mb"].(map[string]any); fm == nil || fm["type"] != "number" {
		t.Fatalf("fit_margin_mb schema = %v, want number", props["fit_margin_mb"])
	}
}
