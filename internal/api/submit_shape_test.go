package api_test

// submit_shape_test.go covers brief S (new file): the silent-zero
// requirements fix at the api layer.
//   - flat top-level requirement keys with no requirements object are
//     LIFTED into requirements (accepted, job view shows the real
//     gpus) and a store_decision {action:'normalized',
//     reason:'flat_requirements'} event rides on the job,
//   - a flat sibling key alongside a requirements object is a 400,
//   - a non-object requirements value is a 400,
//   - explicitly wrong-typed values (nested or lifted-flat) are 400,
//   - an all-zero requirements submit on a non-cpu queue is 400 with the
//     guidance sentence, unless cpu_only:true bypasses it,
//   - the cpu queue with zero requirements stays legal,
//   - cpu_only is validation-only: it is not stored on the job.

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/store"
)

// newShapeService builds a bare Service over an :memory: store for the
// service-level cases (SubmitJob touches only the store).
func newShapeService(t *testing.T) *api.Service {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return api.NewService(st, nil)
}

// findNormalizedEvent reports whether the job's event log carries the
// brief S store_decision {action:'normalized', reason:'flat_requirements'}.
func findNormalizedEvent(t *testing.T, job map[string]any) bool {
	t.Helper()
	events, _ := job["events"].([]any)
	for _, e := range events {
		em, _ := e.(map[string]any)
		if em == nil || em["type"] != "store_decision" {
			continue
		}
		d, _ := em["detail"].(map[string]any)
		if d != nil && d["action"] == "normalized" && d["reason"] == "flat_requirements" {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- flat lift

func TestSubmitFlatKeysLiftedAndEventRecorded(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	// The incident shape: flat args, no requirements object. Accepted via
	// lift (backwards compatible for sloppy agents), NOT rejected.
	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "flat-lift-1",
		"queue":           "gpu",
		"gpus":            1,
		"vram_each_mb":    16000,
		"command":         []string{"bash", "-lc", "echo hi"},
		"submitter":       "flat-test",
	})
	wantCode(t, "POST /v1/jobs (flat lift)", code, http.StatusOK)
	id := idOf(t, m, "flat lift submit")

	code, job := getJSON(t, ts.URL+"/v1/jobs/"+itoa(id))
	wantCode(t, "GET flat job", code, http.StatusOK)
	req, _ := job["requirements"].(map[string]any)
	if req == nil {
		t.Fatalf("requirements missing from job view: %v", job)
	}
	if req["gpus"] != float64(1) || req["vram_each_mb"] != float64(16000) {
		t.Fatalf("lifted requirements = %v, want gpus 1 / vram_each_mb 16000", req)
	}
	if !findNormalizedEvent(t, job) {
		t.Fatalf("normalized store_decision event missing from job events: %v", job["events"])
	}
}

func TestSubmitFlatHostPinLifted(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// host_pin is both a documented top-level field and a requirement key;
	// with NO requirements object it lifts and is never a legal-only-zero
	// submit (the pin is a dimension).
	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "flat-lift-pin",
		"queue":           "gpu",
		"host_pin":        "h1",
		"command":         []string{"true"},
		"submitter":       "flat-test",
	})
	wantCode(t, "POST /v1/jobs (flat host_pin)", code, http.StatusOK)
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoa(idOf(t, m, "flat pin")))
	req, _ := job["requirements"].(map[string]any)
	if req["host_pin"] != "h1" {
		t.Fatalf("requirements.host_pin = %v, want h1 (%v)", req["host_pin"], job)
	}
	if !findNormalizedEvent(t, job) {
		t.Fatalf("normalized event missing for flat host_pin lift: %v", job["events"])
	}
}

func TestSubmitTopLevelHostPinWithRequirementsNotNormalized(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// The documented combo: requirements object + top-level host_pin is
	// NOT the flat-key shape — no rejection, no normalization event.
	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "pin-plus-req",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1},
		"host_pin":        "h1",
		"command":         []string{"true"},
		"submitter":       "flat-test",
	})
	wantCode(t, "POST /v1/jobs (top-level pin + req)", code, http.StatusOK)
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+itoa(idOf(t, m, "pin plus req")))
	if findNormalizedEvent(t, job) {
		t.Fatalf("unexpected normalized event for documented host_pin field: %v", job["events"])
	}
	req, _ := job["requirements"].(map[string]any)
	if req["host_pin"] != "h1" {
		t.Fatalf("host_pin not folded into requirements: %v", job)
	}
}

// ---------------------------------------------------------------- rejections

func TestSubmitFlatKeyAlongsideRequirements400(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// Ambiguous input: a requirements object AND a flat sibling key
	// (other than the documented top-level host_pin) -> 400, nest it.
	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "flat-ambig",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1},
		"gpus":            2,
		"command":         []string{"true"},
		"submitter":       "flat-test",
	})
	wantCode(t, "POST /v1/jobs (ambiguous flat)", code, http.StatusBadRequest)
	if s, _ := m["error"].(string); !strings.Contains(s, "nest") || !strings.Contains(s, "requirements.gpus") {
		t.Fatalf("ambiguous flat error %q should tell the caller to nest (requirements.gpus?)", s)
	}
}

func TestSubmitRequirementsNotObject400(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "req-string",
		"queue":           "gpu",
		"requirements":    "gpus=1",
		"command":         []string{"true"},
		"submitter":       "flat-test",
	})
	wantCode(t, "POST /v1/jobs (requirements string)", code, http.StatusBadRequest)
	if s, _ := m["error"].(string); !strings.Contains(s, "JSON object") {
		t.Fatalf("error %q should demand a JSON object", s)
	}
}

func TestSubmitTypedGarbageNested400(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// Explicitly wrong-typed values inside the requirements object: the
	// typed decode rejects, never silently zero.
	code, _ := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "typed-nested",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": "one"},
		"command":         []string{"true"},
		"submitter":       "flat-test",
	})
	wantCode(t, "POST /v1/jobs (nested gpus:\"one\")", code, http.StatusBadRequest)

	code, _ = postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "typed-nested-tags",
		"queue":           "gpu",
		"requirements":    map[string]any{"tags": "v100"},
		"command":         []string{"true"},
		"submitter":       "flat-test",
	})
	wantCode(t, "POST /v1/jobs (nested tags string)", code, http.StatusBadRequest)
}

func TestSubmitTypedGarbageFlat400(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// The lifted copy keeps the bad type, so the typed decode still 400s.
	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "typed-flat",
		"queue":           "gpu",
		"gpus":            "one",
		"command":         []string{"true"},
		"submitter":       "flat-test",
	})
	wantCode(t, "POST /v1/jobs (flat gpus:\"one\")", code, http.StatusBadRequest)
	if s, _ := m["error"].(string); !strings.Contains(s, "decode body") {
		t.Fatalf("flat typed-garbage error %q should come from the typed decode", s)
	}
}

// ---------------------------------------------------------------- zero-req rule

func TestSubmitZeroRequirementsRejected400(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	// No requirements at all on the gpu queue.
	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "zero-1",
		"queue":           "gpu",
		"command":         []string{"true"},
		"submitter":       "zero-test",
	})
	wantCode(t, "POST /v1/jobs (zero reqs)", code, http.StatusBadRequest)
	s, _ := m["error"].(string)
	if !strings.Contains(s, "requirements are all zero") || !strings.Contains(s, "submit to the cpu queue") {
		t.Fatalf("zero-req error %q missing the guidance sentence", s)
	}

	// Explicit all-zero requirements object: same rejection.
	code, _ = postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "zero-2",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 0, "mem_mb": 0, "tags": []string{}},
		"command":         []string{"true"},
		"submitter":       "zero-test",
	})
	wantCode(t, "POST /v1/jobs (explicit zero object)", code, http.StatusBadRequest)

	// allow_foreign is not a requirement dimension: still zero.
	code, _ = postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "zero-3",
		"queue":           "gpu",
		"requirements":    map[string]any{"allow_foreign": true},
		"command":         []string{"true"},
		"submitter":       "zero-test",
	})
	wantCode(t, "POST /v1/jobs (allow_foreign only)", code, http.StatusBadRequest)
}

func TestSubmitCpuOnlyBypassAccepted(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "cpuonly-1",
		"queue":           "gpu",
		"command":         []string{"true"},
		"submitter":       "zero-test",
		"cpu_only":        true,
	})
	wantCode(t, "POST /v1/jobs (cpu_only bypass)", code, http.StatusOK)
	id := idOf(t, m, "cpu_only submit")

	// Validation-only field: it must not leak into the stored job view.
	code, job := getJSON(t, ts.URL+"/v1/jobs/"+itoa(id))
	wantCode(t, "GET cpu_only job", code, http.StatusOK)
	if _, present := job["cpu_only"]; present {
		t.Fatalf("job view carries cpu_only (must not persist): %v", job)
	}
	req, _ := job["requirements"].(map[string]any)
	if req["gpus"] != float64(0) {
		t.Fatalf("cpu_only job requirements = %v, want untouched zero", req)
	}
}

func TestSubmitCPUQueueZeroRequirementsLegal(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// The cpu queue IS the legitimate zero-requirements pool.
	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "cpuq-1",
		"queue":           "cpu",
		"command":         []string{"true"},
		"submitter":       "zero-test",
	})
	wantCode(t, "POST /v1/jobs (cpu queue zero reqs)", code, http.StatusOK)
	if m["queue"] != "cpu" {
		t.Fatalf("response queue = %v, want cpu", m["queue"])
	}
}

// ---------------------------------------------------------------- service level

func TestSubmitJobServiceLevelZeroGuard(t *testing.T) {
	svc := newShapeService(t)

	// Zero reqs on a non-cpu queue -> the shared guidance error.
	_, _, err := svc.SubmitJob(api.SubmitRequest{
		IdempotencyKey: "svc-zero", Queue: "gpu",
		Command: []string{"true"}, Submitter: "zero-test",
	})
	if err == nil || !strings.Contains(err.Error(), "requirements are all zero") {
		t.Fatalf("SubmitJob(zero reqs, gpu) error = %v, want the all-zero guidance", err)
	}

	// cpu_only bypasses at the service level too.
	view, dup, err := svc.SubmitJob(api.SubmitRequest{
		IdempotencyKey: "svc-cpuonly", Queue: "gpu", CPUOnly: true,
		Command: []string{"true"}, Submitter: "zero-test",
	})
	if err != nil || dup {
		t.Fatalf("SubmitJob(cpu_only) = (dup %v, err %v), want fresh submit", dup, err)
	}
	if view.Req.GPUs != 0 || len(view.Req.Tags) != 0 {
		t.Fatalf("cpu_only submit must not gain phantom requirements: view.Req = %+v", view.Req)
	}

	// cpu queue with zero reqs is legal.
	if _, _, err := svc.SubmitJob(api.SubmitRequest{
		IdempotencyKey: "svc-cpuq", Queue: "cpu",
		Command: []string{"true"}, Submitter: "zero-test",
	}); err != nil {
		t.Fatalf("SubmitJob(cpu queue, zero reqs) error = %v, want nil", err)
	}

	// Tags or cpus count as stated requirements (not zero).
	if _, _, err := svc.SubmitJob(api.SubmitRequest{
		IdempotencyKey: "svc-tags", Queue: "gpu",
		Requirements: store.Requirements{Tags: []string{"a100"}},
		Command:      []string{"true"}, Submitter: "zero-test",
	}); err != nil {
		t.Fatalf("SubmitJob(tags-only reqs) error = %v, want nil", err)
	}
}

func TestSubmitJobNormalizedFlatEvent(t *testing.T) {
	svc := newShapeService(t)
	view, _, err := svc.SubmitJob(api.SubmitRequest{
		IdempotencyKey: "svc-flat", Queue: "gpu",
		Requirements:   store.Requirements{GPUs: 1}, // lifted upstream
		NormalizedFlat: true,
		Command:        []string{"true"}, Submitter: "flat-test",
	})
	if err != nil {
		t.Fatalf("SubmitJob(normalized) error = %v", err)
	}
	events, err := svc.St.EventsFor("job", view.ID)
	if err != nil {
		t.Fatalf("EventsFor: %v", err)
	}
	var found bool
	for _, e := range events {
		if e.Type == "store_decision" &&
			e.Detail["action"] == "normalized" && e.Detail["reason"] == "flat_requirements" {
			found = true
		}
	}
	if !found {
		t.Fatalf("store_decision normalized event missing: %v", events)
	}
}

func itoa(id int64) string { return strconv.FormatInt(id, 10) }
