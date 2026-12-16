package api_test

// capability_api_test.go (brief O, new file only):
//   - POST /v1/jobs accepts requirements.model + requirements.arch and
//     the job view surfaces them,
//   - model/arch count as stated dimensions for the zero-req guard,
//   - flat top-level model/arch lift like the other requirement keys,
//   - whitespace-only values trim to "any",
//   - GET why reports capability_mismatch when the scheduler cannot
//     place a capability-pinned job (cuda V100 fixture, 3090 request).

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/store"
)

func TestSubmitCapabilitySurface(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue": "gpu",
		"requirements": map[string]any{
			"gpus": 1, "model": "3090", "arch": "sm_86",
		},
		"command":         []string{"bash", "-lc", "echo hi"},
		"submitter":       "cap",
		"idempotency_key": "cap-surface",
	})
	if code != http.StatusOK {
		t.Fatalf("submit model/arch: status = %d, want 200 (%v)", code, m)
	}
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoa(idOf(t, m, "cap surface")))
	req, _ := job["requirements"].(map[string]any)
	if req == nil {
		t.Fatalf("requirements missing from job view: %v", job)
	}
	if got, _ := req["model"].(string); got != "3090" {
		t.Fatalf("view requirements.model = %v, want 3090", req["model"])
	}
	if got, _ := req["arch"].(string); got != "sm_86" {
		t.Fatalf("view requirements.arch = %v, want sm_86", req["arch"])
	}
}

func TestCapabilityCountsAsZeroReqDimension(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	for i, req := range []map[string]any{
		{"model": "v100"},
		{"arch": "gfx1201"},
	} {
		key := fmt.Sprintf("cap-zero-%d", i)
		code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
			"queue":           "gpu",
			"requirements":    req,
			"command":         []string{"true"},
			"submitter":       "cap",
			"idempotency_key": key,
		})
		if code != http.StatusOK {
			t.Fatalf("requirements %v alone: status = %d, want 200 (%v)", req, code, m)
		}
	}
}

func TestFlatCapabilityLift(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"gpus":            1,
		"model":           "v100",
		"arch":            "sm_70",
		"command":         []string{"true"},
		"submitter":       "cap",
		"idempotency_key": "cap-flat",
	})
	if code != http.StatusOK {
		t.Fatalf("flat model/arch: status = %d, want 200 (%v)", code, m)
	}
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoa(idOf(t, m, "cap flat")))
	req, _ := job["requirements"].(map[string]any)
	if got, _ := req["model"].(string); got != "v100" {
		t.Fatalf("lifted requirements.model = %v, want v100 (%v)", req["model"], job)
	}
	if got, _ := req["arch"].(string); got != "sm_70" {
		t.Fatalf("lifted requirements.arch = %v, want sm_70 (%v)", req["arch"], job)
	}
	// flat sibling alongside a requirements object: ambiguous -> 400
	code, m, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1},
		"model":           "3090",
		"command":         []string{"true"},
		"submitter":       "cap",
		"idempotency_key": "cap-flat-ambig",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("flat model + requirements object: status = %d, want 400 (%v)", code, m)
	}
}

func TestCapabilityWhitespaceTrimsToAny(t *testing.T) {
	svc, _, _ := newAPIFixture(t)
	// A whitespace-only model/arch is not a stated dimension: with gpus
	// absent the zero-req guard must still fire (trimmed values count
	// as unset).
	_, _, err := svc.SubmitJob(api.SubmitRequest{
		Queue:          "gpu",
		IdempotencyKey: "cap-ws-zero",
		Requirements:   store.Requirements{Model: "   ", Arch: "	"},
		Command:        []string{"true"},
		Submitter:      "cap",
	})
	if err == nil || !strings.Contains(err.Error(), "all zero") {
		t.Fatalf("whitespace-only model/arch submit err = %v, want the zero-req rejection", err)
	}
	// gpus stated: the padded model trims, arch whitespace trims to "".
	view, _, err := svc.SubmitJob(api.SubmitRequest{
		Queue:          "gpu",
		IdempotencyKey: "cap-ws-trim",
		Requirements:   store.Requirements{GPUs: 1, Model: " 3090 ", Arch: " "},
		Command:        []string{"true"},
		Submitter:      "cap",
	})
	if err != nil {
		t.Fatalf("submit padded model: %v", err)
	}
	if view.Req.Model != "3090" {
		t.Fatalf("Req.Model = %q, want trimmed 3090", view.Req.Model)
	}
	if view.Req.Arch != "" {
		t.Fatalf("Req.Arch = %q, want whitespace trimmed to empty", view.Req.Arch)
	}
}

func TestWhyCapabilityMismatch(t *testing.T) {
	svc, ts, _ := newAPIFixture(t)
	// fixture fleet: h1 with a single CUDA V100. Submit a 3090-pinned job.
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "model": "3090"},
		"command":         []string{"true"},
		"submitter":       "cap",
		"idempotency_key": "cap-why",
	})
	if code != http.StatusOK {
		t.Fatalf("submit: %d (%v)", code, m)
	}
	id := idOf(t, m, "cap-why submit")
	if _, err := svc.Sched.AdmitOnce(context.Background(), time.Now().Unix()); err != nil {
		t.Fatalf("AdmitOnce: %v", err)
	}
	code, why := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d/why", ts.URL, id))
	wantCode(t, "GET why", code, http.StatusOK)
	// The V100 fails the substring; the whole pool misses but new
	// hardware could arrive, so either the dynamic capability_mismatch
	// or the static unsatisfiable classification is acceptable — never
	// a plain no_fit, and never a blocker.
	reason, _ := why["reason"].(string)
	if reason != "capability_mismatch" && reason != "unsatisfiable" {
		t.Fatalf("why reason = %v, want capability_mismatch/unsatisfiable (%v)", why["reason"], why)
	}
	d, _ := why["detail"].(string)
	if !strings.Contains(d, "3090") {
		t.Fatalf("why detail = %q, want the requested model named", d)
	}
}
