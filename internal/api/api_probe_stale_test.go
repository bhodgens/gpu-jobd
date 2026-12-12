// api_probe_stale_test.go covers the issue-#94 freshness surface on
// GET /v1/devices: the device view gains last_probe_at (unix s or null)
// and probe_stale (bool), and the submit flow is unaffected by them.
// Shape assertions are null-tolerant: the keys must exist, values may be
// null depending on store seeding.
package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
)

// TestDeviceViewProbeFreshnessKeys: every device object in the
// GET /v1/devices array carries last_probe_at and probe_stale, with the
// right types (number-or-null and bool).
func TestDeviceViewProbeFreshnessKeys(t *testing.T) {
	_, ts, _ := newWatchdogFixture(t)

	resp, err := http.Get(ts.URL + "/v1/devices")
	if err != nil {
		t.Fatalf("GET /v1/devices: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var devs []map[string]any
	if err := json.Unmarshal(body, &devs); err != nil {
		t.Fatalf("decode devices %q: %v", body, err)
	}
	if len(devs) == 0 {
		t.Fatalf("fixture produced no devices")
	}
	for _, d := range devs {
		if _, ok := d["last_probe_at"]; !ok {
			t.Fatalf("device %v missing last_probe_at key", d["ext_id"])
		}
		if d["last_probe_at"] != nil {
			if _, ok := d["last_probe_at"].(float64); !ok {
				t.Fatalf("last_probe_at = %v (%T), want number or null",
					d["last_probe_at"], d["last_probe_at"])
			}
		}
		ps, ok := d["probe_stale"].(bool)
		if !ok {
			t.Fatalf("probe_stale = %v (%T), want bool", d["probe_stale"], d["probe_stale"])
		}
		// state must still be present and stale is a legal value now.
		if _, ok := d["state"].(string); !ok {
			t.Fatalf("state = %v, want string", d["state"])
		}
		_ = ps
	}
}

// TestSubmitUnchangedWithProbeFreshness: submitting a job after the
// freshness fields landed still returns the same response shape (id,
// duplicate) — the device-view change must not disturb POST /v1/jobs.
func TestSubmitUnchangedWithProbeFreshness(t *testing.T) {
	_, ts, _ := newWatchdogFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "probe-freshness-submit-1",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "vram_each_mb": 16000},
		"command":         []string{"bash", "-lc", "echo hi"},
		"submitter":       "probe-freshness-test",
	})
	wantCode(t, "POST /v1/jobs", code, http.StatusOK)
	id := idOf(t, m, "submit")
	if m["duplicate"] != false {
		t.Fatalf("duplicate = %v, want false", m["duplicate"])
	}

	// And the job is fetchable by the id the submit reported.
	code, job := getJSON(t, ts.URL+"/v1/jobs/"+fmt.Sprint(id))
	wantCode(t, "GET /v1/jobs/{id}", code, http.StatusOK)
	if job["state"] != "queued" {
		t.Fatalf("state = %v, want queued", job["state"])
	}
}
