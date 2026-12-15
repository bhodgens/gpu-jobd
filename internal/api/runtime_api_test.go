package api_test

// runtime_api_test.go (brief M, new file only):
//   - POST /v1/jobs accepts requirements.runtime and the job view
//     surfaces it,
//   - an unknown runtime value is a 400,
//   - runtime counts as a requirements dimension for the zero-req guard,
//   - a flat top-level "runtime" key lifts into requirements like the
//     other keys (brief S machinery),
//   - GET /v1/jobs/{id}/why reports runtime_mismatch for a job the
//     scheduler cannot place on runtime grounds (cuda-only fixture).

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSubmitRuntimeSurface(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	// all valid enum values submit 200 and round-trip on the job view
	for i, rt := range []string{"", "cuda", "rocm", "none"} {
		key := fmt.Sprintf("rt-view-%d", i)
		code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
			"queue":           "gpu",
			"requirements":    map[string]any{"gpus": 1, "runtime": rt},
			"command":         []string{"bash", "-lc", "echo hi"},
			"submitter":       "rt",
			"idempotency_key": key,
		})
		if code != http.StatusOK {
			t.Fatalf("submit runtime=%q: status = %d, want 200 (%v)", rt, code, m)
		}
		_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoa(idOf(t, m, "rt view submit")))
		req, _ := job["requirements"].(map[string]any)
		if req == nil {
			t.Fatalf("requirements missing from job view: %v", job)
		}
		if got, _ := req["runtime"].(string); got != rt {
			t.Fatalf("view requirements.runtime = %q, want %q", got, rt)
		}
	}
}

func TestSubmitBadRuntimeIs400(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "runtime": "opencl"},
		"command":         []string{"true"},
		"submitter":       "rt",
		"idempotency_key": "rt-bad",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("bad runtime: status = %d, want 400 (%v)", code, m)
	}
	if s, _ := m["error"].(string); !strings.Contains(s, "runtime") {
		t.Fatalf("bad runtime error = %v, want it to name runtime", m["error"])
	}
}

func TestRuntimeCountsAsZeroReqDimension(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// runtime alone is a stated constraint: not an all-zero submit.
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"requirements":    map[string]any{"runtime": "cuda"},
		"command":         []string{"true"},
		"submitter":       "rt",
		"idempotency_key": "rt-zero-dim",
	})
	if code != http.StatusOK {
		t.Fatalf("runtime-only requirements: status = %d, want 200 (%v)", code, m)
	}
}

func TestFlatRuntimeLift(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// flat top-level runtime with no requirements object: lifted (200)
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"gpus":            1,
		"runtime":         "rocm",
		"command":         []string{"true"},
		"submitter":       "rt",
		"idempotency_key": "rt-flat",
	})
	if code != http.StatusOK {
		t.Fatalf("flat runtime: status = %d, want 200 (%v)", code, m)
	}
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoa(idOf(t, m, "rt flat")))
	req, _ := job["requirements"].(map[string]any)
	if got, _ := req["runtime"].(string); got != "rocm" {
		t.Fatalf("lifted requirements.runtime = %q, want rocm (view %v)", got, job)
	}
	// flat sibling alongside a requirements object: ambiguous -> 400
	code, m, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1},
		"runtime":         "cuda",
		"command":         []string{"true"},
		"submitter":       "rt",
		"idempotency_key": "rt-flat-ambig",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("flat runtime + requirements object: status = %d, want 400 (%v)", code, m)
	}
}

func TestWhyRuntimeMismatch(t *testing.T) {
	svc, ts, _ := newAPIFixture(t)
	// fixture fleet: h1 with a single CUDA card. Submit a rocm job.
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "runtime": "rocm"},
		"command":         []string{"true"},
		"submitter":       "rt",
		"idempotency_key": "rt-why",
	})
	if code != http.StatusOK {
		t.Fatalf("submit: %d (%v)", code, m)
	}
	id := idOf(t, m, "rt-why submit")
	// drive one admission tick through the Service (same path ServeLoop uses)
	if _, err := svc.Sched.AdmitOnce(context.Background(), time.Now().Unix()); err != nil {
		t.Fatalf("AdmitOnce: %v", err)
	}
	code, why := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d/why", ts.URL, id))
	wantCode(t, "GET why", code, http.StatusOK)
	if why["reason"] != "runtime_mismatch" {
		t.Fatalf("why reason = %v, want runtime_mismatch (%v)", why["reason"], why)
	}
	d, _ := why["detail"].(string)
	if !strings.Contains(d, "cuda") {
		t.Fatalf("why detail = %q, want the device runtime named", d)
	}
}
