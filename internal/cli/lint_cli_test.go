package cli_test

// lint_cli_test.go (brief L item 5, cli half): `jobd submit` with a
// command loading an oversize model -> the broker's 400 is printed
// verbatim (exit 1); `--lint-override` sends lint_override:true and the
// submit succeeds.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeCLIBigModel(t *testing.T, name string, n int64) string {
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

func TestCLISubmitLintRejectionPrintsFinding(t *testing.T) {
	newCLIFixture(t)
	model := writeCLIBigModel(t, "big.gguf", 60*1024*1024*1024) // 61440MB > 16000MB

	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1",
		"--vram", "16000mb", "--json", "--", "llama-bench", "-m", model)
	if code == 0 {
		t.Fatalf("oversize submit exit = 0, want nonzero (output: %q)", out)
	}
	// Verbatim finding text (brief L item 3).
	if !strings.Contains(out, "does not fit declared vram requirement") {
		t.Fatalf("output %q lacks the CRITICAL lint message verbatim", out)
	}
}

func TestCLISubmitLintOverrideFlag(t *testing.T) {
	newCLIFixture(t)
	model := writeCLIBigModel(t, "big.gguf", 60*1024*1024*1024)

	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1",
		"--vram", "16000mb", "--lint-override", "--json", "--", "llama-bench", "-m", model)
	if code != 0 {
		t.Fatalf("submit --lint-override exit = %d, want 0 (output: %q)", code, out)
	}
	if !strings.Contains(out, "\"id\"") {
		t.Fatalf("submit --lint-override output lacks job id: %q", out)
	}
}
