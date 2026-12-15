package lint

// lint_test.go (brief L item 5): gguf path detection incl. quoted inside
// bash -c strings; sharded sums via temp fixture files; non-model commands
// -> no findings; missing path -> WARN only.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpu-jobd/internal/store"
)

// writeFile creates a file of exactly n bytes (sparse-free: one write).
func writeFile(t *testing.T, path string, n int64) {
	t.Helper()
	if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

const (
	mib      = int64(1) << 20
	miB3     = 3 * mib
	miB10    = 10 * mib
	miB25off = 25*mib + 1000 // rounds up to 26 MiB, over a 25MB budget
)

func TestCheckEmptyCommand(t *testing.T) {
	f, err := Check(nil, store.Requirements{GPUs: 1, VRAMEachMB: 16000})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if f.HasFindings() {
		t.Fatalf("want no findings for empty command, got %+v", f.Items)
	}
}

func TestCheckNoGPURequirements(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "big.gguf")
	writeFile(t, model, 100*mib)
	// gpus==0 and vram==0: the lint does not run (zero-req path is
	// blocked elsewhere for gpu queues).
	f, err := Check([]string{"llama-bench", "-m", model}, store.Requirements{CPUs: 2})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if f.HasFindings() {
		t.Fatalf("want no findings without gpu requirements, got %+v", f.Items)
	}
}

func TestCheckFitsNoFinding(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "small.gguf")
	writeFile(t, model, miB3)
	f, err := Check([]string{"llama-bench", "-m", model},
		store.Requirements{GPUs: 1, VRAMEachMB: 16000})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if f.HasFindings() {
		t.Fatalf("want no findings when model fits, got %+v", f.Items)
	}
}

func TestCheckCriticalOversize(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "big.gguf")
	writeFile(t, model, 60*mib)
	f, err := Check([]string{"llama-bench", "-m", model},
		store.Requirements{GPUs: 1, VRAMEachMB: 50})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !f.HasCritical() {
		t.Fatalf("want a CRITICAL finding, got %+v", f.Items)
	}
	msg := f.Messages(LevelCritical)[0]
	for _, want := range []string{"does not fit", "60MB", "50MB", "raise --vram to >= "} {
		if !strings.Contains(msg, want) {
			t.Errorf("critical message %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "OOM") != true {
		t.Errorf("critical message %q should mention the OOM consequence", msg)
	}
}

func TestCheckShardedSum(t *testing.T) {
	dir := t.TempDir()
	// Three shards of ~10MiB each -> summed 30MiB > declared 16000MB? No:
	// 30MiB=31MB > 16000? 31 < 16000, fits. Use 16MB budget instead.
	for _, i := range []string{"00001", "00002", "00003"} {
		writeFile(t, filepath.Join(dir, "model-"+i+"-of-00003.gguf"), miB10)
	}
	f, err := Check([]string{"llama-bench", "-m", filepath.Join(dir, "model-00001-of-00003.gguf")},
		store.Requirements{GPUs: 1, VRAMEachMB: 25})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !f.HasCritical() {
		t.Fatalf("want CRITICAL: 3x10MiB shards must sum past 25MB, got %+v", f.Items)
	}
	// The reported size must be the SUM (30MiB), not one shard.
	if got := f.Items[0].SizeMB; got != 30 {
		t.Errorf("SizeMB = %d, want 30 (summed shards)", got)
	}
}

func TestCheckShardedBothShardsListed(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "model-00001-of-00002.gguf")
	b := filepath.Join(dir, "model-00002-of-00002.gguf")
	writeFile(t, a, miB10)
	writeFile(t, b, miB10)
	f, err := Check([]string{"llama-bench", "-m", a, "--extra", b},
		store.Requirements{GPUs: 1, VRAMEachMB: 15})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if n := len(f.Messages(LevelCritical)); n != 1 {
		t.Fatalf("want exactly 1 CRITICAL (shard group deduped), got %d: %+v", n, f.Items)
	}
	if got := f.Items[0].SizeMB; got != 20 {
		t.Errorf("SizeMB = %d, want 20", got)
	}
}

func TestCheckMissingPathWarnOnly(t *testing.T) {
	f, err := Check([]string{"llama-bench", "-m", "/nonexistent/models/borg.gguf"},
		store.Requirements{GPUs: 1, VRAMEachMB: 16000})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if f.HasCritical() {
		t.Fatalf("missing path must WARN, not CRITICAL: %+v", f.Items)
	}
	warns := f.Messages(LevelWarn)
	if len(warns) != 1 || !strings.Contains(warns[0], "not visible to broker host") {
		t.Fatalf("want one broker-visible WARN, got %+v", f.Items)
	}
}

func TestCheckBashCQuoted(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "spaced dir.gguf")
	writeFile(t, model, 40*mib)
	inner := `llama-bench -m '` + model + `' -p 512`
	f, err := Check([]string{"bash", "-c", inner},
		store.Requirements{GPUs: 1, VRAMEachMB: 30})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !f.HasCritical() {
		t.Fatalf("want CRITICAL from quoted bash -c path, got %+v", f.Items)
	}
}

func TestCheckBashCDoubleQuoted(t *testing.T) {
	f, err := Check([]string{"/bin/bash", "-lc", `llama-cli --model "/borg/models/llama.gguf"`},
		store.Requirements{GPUs: 1, VRAMEachMB: 16000})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	warns := f.Messages(LevelWarn)
	if len(warns) != 1 || !strings.Contains(warns[0], "/borg/models/llama.gguf") {
		t.Fatalf("want WARN for quoted --model path, got %+v", f.Items)
	}
}

func TestCheckFlagForms(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "m.gguf")
	writeFile(t, model, 50*mib)
	req := store.Requirements{GPUs: 1, VRAMEachMB: 20}
	cases := []struct {
		name string
		argv []string
	}{
		{"-m next", []string{"llama-bench", "-m", model}},
		{"-m attached", []string{"llama-bench", "-m" + model}},
		{"--model=eq", []string{"llama-bench", "--model=" + model}},
		{"--model next", []string{"llama-bench", "--model", model}},
		{"--model-q4 next", []string{"llama-bench", "--model-q4_k_x", model}},
		{"--lora next", []string{"text-gen-webui", "--lora", model}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := Check(tc.argv, req)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if !f.HasCritical() {
				t.Fatalf("want CRITICAL for %v, got %+v", tc.argv, f.Items)
			}
		})
	}
}

func TestCheckNonModelCommandsNoFindings(t *testing.T) {
	cases := [][]string{
		{"pytest", "-m", "slow"},                     // -m value is not a path
		{"python", "train.py", "--epochs", "3"},      // no model flag
		{"sh", "-c", "echo hello"},                   // shell string, no flags
		{"git", "commit", "-m", "add model notes"},   // -m prose, no slash/ext
		{"grep", "-m", "5", "pattern", "/etc/hosts"}, // -m count
	}
	for _, argv := range cases {
		f, err := Check(argv, store.Requirements{GPUs: 1, VRAMEachMB: 16000})
		if err != nil {
			t.Fatalf("Check(%v): %v", argv, err)
		}
		if f.HasFindings() {
			t.Errorf("Check(%v): want no findings, got %+v", argv, f.Items)
		}
	}
}

func TestCheckSafetensorsAndPt(t *testing.T) {
	dir := t.TempDir()
	st := filepath.Join(dir, "weights.safetensors")
	pt := filepath.Join(dir, "clip.pt")
	writeFile(t, st, 30*mib)
	writeFile(t, pt, 5*mib)
	f, err := Check([]string{"run", "--model", st, "--lora", pt},
		store.Requirements{GPUs: 1, VRAMEachMB: 20})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if n := len(f.Messages(LevelCritical)); n != 1 {
		t.Fatalf("want 1 CRITICAL (safetensors over budget), got %d: %+v", n, f.Items)
	}
	if !strings.Contains(f.Messages(LevelCritical)[0], "weights.safetensors") {
		t.Errorf("critical should name the safetensors file: %q", f.Messages(LevelCritical)[0])
	}
}

func TestCheckVramDeclaredGPUsButModelFitsZeroVram(t *testing.T) {
	// gpus>0 but vram_each_mb==0: nothing to compare against -> at most
	// the model is noted; must never CRITICAL (brief L skip rule).
	dir := t.TempDir()
	model := filepath.Join(dir, "x.gguf")
	writeFile(t, model, 100*mib)
	f, err := Check([]string{"llama-bench", "-m", model},
		store.Requirements{GPUs: 1})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if f.HasCritical() {
		t.Fatalf("vram_each_mb==0 must not CRITICAL, got %+v", f.Items)
	}
}

func TestParseShard(t *testing.T) {
	cases := []struct {
		path                    string
		prefix, idx, total, ext string
		ok                      bool
	}{
		{"/a/model-00001-of-00002.gguf", "/a/model", "00001", "00002", ".gguf", true},
		{"model-00003-of-00010.safetensors", "model", "00003", "00010", ".safetensors", true},
		{"/a/plain.gguf", "", "", "", "", false},
		{"/a/model-01of02.gguf", "", "", "", "", false},
		{"/a/-00001-of-00002.gguf", "/a/", "00001", "00002", ".gguf", true},
	}
	for _, tc := range cases {
		p, i, tot, e, ok := parseShard(tc.path)
		if ok != tc.ok || p != tc.prefix || i != tc.idx || tot != tc.total || e != tc.ext {
			t.Errorf("parseShard(%q) = (%q,%q,%q,%q,%v), want (%q,%q,%q,%q,%v)",
				tc.path, p, i, tot, e, ok, tc.prefix, tc.idx, tc.total, tc.ext, tc.ok)
		}
	}
}

func TestBytesToMiB(t *testing.T) {
	if got := bytesToMiB(miB25off); got != 26 {
		t.Errorf("bytesToMiB round-up = %d, want 26", got)
	}
	if got := bytesToMiB(0); got != 0 {
		t.Errorf("bytesToMiB(0) = %d, want 0", got)
	}
}
