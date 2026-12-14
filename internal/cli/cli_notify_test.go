package cli_test

// notify_cli_test.go (brief H item 8): `jobd submit --notify URL` sends
// notify_url in the POST body; the broker persists it (pending) and rejects
// bad URLs with a nonzero exit + error text.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

// TestCLISubmitNotifyFlag: --notify https://... lands as notify_url on the
// created job (fetched back over the API).
func TestCLISubmitNotifyFlag(t *testing.T) {
	newCLIFixture(t)

	const webhook = "https://hooks.example.com/jobd"
	// (brief S edit: --gpus 1 — a bare zero-req gpu-queue submit exits 1
	// by design now.)
	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--notify", webhook, "--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit --notify exit = %d, want 0 (output: %q)", code, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
		t.Fatalf("submit --json decode: %v (output %q)", err, out)
	}
	idF, ok := m["id"].(float64)
	if !ok {
		t.Fatalf("submit response missing numeric id: %v", m)
	}

	resp, err := http.Get(fmt.Sprintf("%s/v1/jobs/%d", os.Getenv("JOBD_URL"), int64(idF)))
	if err != nil {
		t.Fatalf("GET job: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var job map[string]any
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatalf("decode job view: %v (%s)", err, body)
	}
	if job["notify_url"] != webhook {
		t.Fatalf("notify_url = %v, want %q", job["notify_url"], webhook)
	}
	if job["notify_state"] != "pending" {
		t.Fatalf("notify_state = %v, want pending", job["notify_state"])
	}
}

// TestCLISubmitRejectsBadNotifyURL: ftp:// is not http/https -> the CLI
// surfaces the broker's 400 and exits nonzero.
func TestCLISubmitRejectsBadNotifyURL(t *testing.T) {
	newCLIFixture(t)

	// (brief S edit: --gpus 1 added — without a requirement dimension the
	// CLI pre-check now fires first and the notify_url check is never
	// reached.)
	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--notify", "ftp://nope.example/x", "--", "true")
	if code == 0 {
		t.Fatalf("submit --notify ftp:// exit = 0, want nonzero (output: %q)", out)
	}
	if !strings.Contains(out, "notify_url") {
		t.Fatalf("error output %q does not mention notify_url", out)
	}
}
