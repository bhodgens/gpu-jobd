package api_test

// lint_api_test.go (brief L item 5, api half): submit-time model-size
// lint. A real fixture model file larger than the declared vram_each_mb
// -> HTTP 400 quoting the finding; lint_override:true -> created with a
// store_decision {action:'lint'} event; an unresolvable path -> created
// with a WARN finding event (never blocked).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeModelFile creates a SPARSE file of exactly n bytes under a fresh
// temp dir: Truncate stamps the stat size without allocating disk, so a
// lint fixture can model a 60GB GGUF for pennies.
func writeModelFile(t *testing.T, name string, n int64) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create model: %v", err)
	}
	if err := f.Truncate(n); err != nil {
		t.Fatalf("truncate model: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close model: %v", err)
	}
	return p
}

// lintSubmit posts a submit whose command loads modelPath on a 16000MB
// budget, optionally with lint_override.
func lintSubmit(t *testing.T, url, modelPath string, override bool) (int, map[string]any) {
	t.Helper()
	body := map[string]any{
		"idempotency_key": fmt.Sprintf("lint-%s-%v", filepath.Base(modelPath), override),
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "vram_each_mb": 16000},
		"command":         []string{"llama-bench", "-m", modelPath},
		"submitter":       "lint-test",
	}
	if override {
		body["lint_override"] = true
	}
	return postJSON(t, url+"/v1/jobs", body)
}

// findEvent locates an event by type + detail.action in a job view.
func findEvent(job map[string]any, typ, action string) map[string]any {
	events, _ := job["events"].([]any)
	for _, e := range events {
		em, _ := e.(map[string]any)
		d, _ := em["detail"].(map[string]any)
		if em["type"] == typ && d["action"] == action {
			return em
		}
	}
	return nil
}

func TestSubmitLintRejectsOversizeModel(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	// 60GiB sparse file > declared 16000MB budget -> CRITICAL -> 400.
	model := writeModelFile(t, "oversize.gguf", 60*1024*1024*1024)
	code, m := lintSubmit(t, ts.URL, model, false)
	if code != 400 {
		t.Fatalf("lint reject: status = %d, want 400 (body %v)", code, m)
	}
	errStr, _ := m["error"].(string)
	if !strings.Contains(errStr, "does not fit") {
		t.Fatalf("error %q does not quote the CRITICAL finding", errStr)
	}
}

func TestSubmitLintOverrideAcceptsOversizeModel(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	model := writeModelFile(t, "oversize.gguf", 60*1024*1024*1024)
	code, m := lintSubmit(t, ts.URL, model, true)
	if code != 200 {
		t.Fatalf("lint_override: status = %d, want 200 (body %v)", code, m)
	}
	idF, _ := m["id"].(float64)
	if idF <= 0 {
		t.Fatalf("lint_override: no job id in %v", m)
	}
	// lint_override is validation-only: the persisted job must not echo it.
	if _, job := getJSON(t, ts.URL+"/v1/jobs/"+fmt.Sprint(int64(idF))); job["lint_override"] != nil {
		t.Errorf("job view carries lint_override; must not be persisted: %v", job["lint_override"])
	}
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+fmt.Sprint(int64(idF)))
	ev := findEvent(job, "store_decision", "lint")
	if ev == nil {
		t.Fatalf("lint store_decision event missing; events: %v", job["events"])
	}
	detail, _ := ev["detail"].(map[string]any)
	findings, _ := detail["findings"].([]any)
	if len(findings) == 0 {
		t.Fatalf("lint event detail has no findings: %v", detail)
	}
	f0, _ := findings[0].(map[string]any)
	if f0["level"] != "critical" {
		t.Errorf("finding level = %v, want critical", f0["level"])
	}
}

func TestSubmitLintUnresolvablePathWarnsAndCreates(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	// A path the broker filesystem cannot see (borg-pinned): WARN, not a
	// block.
	code, m := lintSubmit(t, ts.URL, "/borg/models/never-here.gguf", false)
	if code != 200 {
		t.Fatalf("unresolvable path: status = %d, want 200 (body %v)", code, m)
	}
	idF, _ := m["id"].(float64)
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+fmt.Sprint(int64(idF)))
	ev := findEvent(job, "store_decision", "lint")
	if ev == nil {
		t.Fatalf("WARN-path job missing lint store_decision event; events: %v", job["events"])
	}
	detail, _ := ev["detail"].(map[string]any)
	raw, _ := json.Marshal(detail["findings"])
	if !strings.Contains(string(raw), "not visible to broker host") {
		t.Errorf("findings lack the not-visible WARN text: %s", raw)
	}
	if strings.Contains(string(raw), `"level":"critical"`) {
		t.Errorf("unresolvable path produced a CRITICAL finding: %s", raw)
	}
}

func TestSubmitLintNoModelNoEvent(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	body := map[string]any{
		"idempotency_key": "lint-clean",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "vram_each_mb": 16000},
		"command":         []string{"pytest", "-m", "gpu"},
		"submitter":       "lint-test",
	}
	code, m := postJSON(t, ts.URL+"/v1/jobs", body)
	if code != 200 {
		t.Fatalf("clean submit: status = %d, want 200 (body %v)", code, m)
	}
	idF, _ := m["id"].(float64)
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+fmt.Sprint(int64(idF)))
	if ev := findEvent(job, "store_decision", "lint"); ev != nil {
		t.Errorf("model-free command recorded a lint event: %v", ev)
	}
}

func TestSubmitLintShardedSum(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	dir := t.TempDir()
	for _, i := range []string{"00001", "00002"} {
		if err := os.WriteFile(filepath.Join(dir, "x-"+i+"-of-00002.gguf"),
			make([]byte, 40*1024*1024), 0o644); err != nil {
			t.Fatalf("write shard: %v", err)
		}
	}
	// Each shard is 40MiB (~41MB); the summed 80MB must bust the 60MB
	// declared budget even though no single shard does (60 >= 41).
	body := map[string]any{
		"idempotency_key": "lint-shard",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "vram_each_mb": 60},
		"command":         []string{"llama-bench", "-m", filepath.Join(dir, "x-00001-of-00002.gguf")},
		"submitter":       "lint-test",
	}
	code, m := postJSON(t, ts.URL+"/v1/jobs", body)
	if code != 400 {
		t.Fatalf("shard sum: status = %d, want 400 (body %v)", code, m)
	}
	errStr, _ := m["error"].(string)
	// 2x40MiB = 80MB summed: the message must report the sum, not 40MB.
	if !strings.Contains(errStr, "80MB") {
		t.Fatalf("error %q should report the summed 80MB, not per-shard", errStr)
	}
}
