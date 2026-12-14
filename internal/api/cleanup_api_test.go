package api_test

// cleanup_api_test.go covers brief K (api/cli/mcp surfaces): the submit
// body's cleanup_orphans flag is stored and surfaced by JobView, defaults
// to false, and round-trips through GET /v1/jobs/{id}.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/store"
)

// TestSubmitCleanupOrphansStored: POST with cleanup_orphans:true -> the
// JobView (GET /v1/jobs/{id}) reports cleanup_orphans true; since brief R
// (2026-12-14) a plain submit without the field DEFAULTS to true, and an
// explicit false opts out.
func TestSubmitCleanupOrphansStored(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	onBody := submitBody("cleanup-api-on")
	onBody["cleanup_orphans"] = true
	code, m := postJSON(t, ts.URL+"/v1/jobs", onBody)
	wantCode(t, "POST /v1/jobs (cleanup on)", code, http.StatusOK)
	id := idOf(t, m, "cleanup on submit")

	code, view := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, id))
	wantCode(t, "GET cleanup job", code, http.StatusOK)
	if view["cleanup_orphans"] != true {
		t.Fatalf("cleanup_orphans = %v, want true (%v)", view["cleanup_orphans"], view)
	}

	// Absent field -> default true (brief R).
	offBody := submitBody("cleanup-api-default")
	code, m = postJSON(t, ts.URL+"/v1/jobs", offBody)
	wantCode(t, "POST /v1/jobs (cleanup default)", code, http.StatusOK)
	id = idOf(t, m, "cleanup default submit")
	code, view = getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, id))
	wantCode(t, "GET default job", code, http.StatusOK)
	if view["cleanup_orphans"] != true {
		t.Fatalf("cleanup_orphans = %v, want true (default since brief R)", view["cleanup_orphans"])
	}

	// Explicit false opts out.
	disBody := submitBody("cleanup-api-off")
	disBody["cleanup_orphans"] = false
	code, m = postJSON(t, ts.URL+"/v1/jobs", disBody)
	wantCode(t, "POST /v1/jobs (cleanup off)", code, http.StatusOK)
	id = idOf(t, m, "cleanup off submit")
	code, view = getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, id))
	wantCode(t, "GET disabled job", code, http.StatusOK)
	if view["cleanup_orphans"] != false {
		t.Fatalf("cleanup_orphans = %v, want false (explicit opt-out)", view["cleanup_orphans"])
	}
}

// TestSubmitRequestCleanupOrphans: the Service-level SubmitRequest carries
// the flag straight to the stored row (independent of the HTTP decoder).
func TestSubmitRequestCleanupOrphans(t *testing.T) {
	svc, _, _ := newAPIFixture(t)
	view, dup, err := svc.SubmitJob(api.SubmitRequest{
		IdempotencyKey: "svc-cleanup-on",
		Queue:          "gpu",
		Requirements:   store.Requirements{GPUs: 1, VRAMEachMB: 16000},
		Command:        []string{"true"},
		Submitter:      "cleanup-test",
		CleanupOrphans: ptrBool(true),
	})
	if err != nil || dup {
		t.Fatalf("SubmitJob = (dup %v, err %v), want fresh submit", dup, err)
	}
	if !view.CleanupOrphans {
		t.Fatalf("view.CleanupOrphans = false, want true")
	}
	// JSON view exposes the snake_case key.
	b, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal JobView: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("unmarshal JobView JSON: %v", err)
	}
	if raw["cleanup_orphans"] != true {
		t.Fatalf("JobView JSON cleanup_orphans = %v, want true", raw["cleanup_orphans"])
	}
}

func ptrBool(b bool) *bool { return &b }
