package mcp

// lint_mcp_test.go (brief L item 5, mcp half): job_submit's lint_override
// boolean arg reaches the broker body verbatim, and the tool schema
// advertises it (auto model-size lint description).

import (
	"encoding/json"
	"testing"
)

func TestMCPLintOverridePassthrough(t *testing.T) {
	f := newFixture(t)
	_, e := call(t, f, "job_submit", map[string]any{
		"queue":         "gpu",
		"command":       []any{"llama-bench", "-m", "/models/big.gguf"},
		"requirements":  map[string]any{"gpus": float64(1), "vram_each_mb": float64(16000)},
		"lint_override": true,
	})
	if e != nil {
		t.Fatalf("job_submit error: %+v", e)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("decode recorded body: %v", err)
	}
	if body["lint_override"] != true {
		t.Fatalf("broker body lint_override = %v, want true (%s)", body["lint_override"], f.lastBody)
	}
}

func TestMCPLintOverrideAbsentStaysAbsent(t *testing.T) {
	f := newFixture(t)
	_, e := call(t, f, "job_submit", map[string]any{
		"queue":        "gpu",
		"command":      []any{"true"},
		"requirements": map[string]any{"gpus": float64(1)},
	})
	if e != nil {
		t.Fatalf("job_submit error: %+v", e)
	}
	var body map[string]any
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("decode recorded body: %v", err)
	}
	if _, ok := body["lint_override"]; ok {
		t.Fatalf("unset lint_override leaked into body: %s", f.lastBody)
	}
}

func TestMCPSubmitSchemaAdvertisesLintOverride(t *testing.T) {
	tl, ok := toolByName["job_submit"]
	if !ok {
		t.Fatal("job_submit tool missing")
	}
	props, _ := tl.inputSchema["properties"].(map[string]any)
	prop, ok := props["lint_override"].(map[string]any)
	if !ok {
		t.Fatalf("job_submit schema lacks lint_override property: %v", props)
	}
	if prop["type"] != "boolean" {
		t.Errorf("lint_override type = %v, want boolean", prop["type"])
	}
	d, _ := prop["description"].(string)
	if d == "" {
		t.Error("lint_override property lacks a description")
	}
}
