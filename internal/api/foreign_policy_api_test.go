package api_test

// foreign_policy_api_test.go covers brief P (api half, new file only):
//   - POST /v1/jobs accepts foreign_policy (top-level) + fit_margin_mb,
//     surfaces them (with legacy allow_foreign) on the job view,
//   - a bad foreign_policy value is a 400,
//   - legacy allow_foreign=true (no policy) maps to ignore,
//   - an explicit policy wins over the boolean,
//   - requirements-level foreign_policy/fit_margin_mb are accepted too
//     (the SPA posts both positions),
//   - GET /v1/fences lists ALL fences incl. cleared history with the
//     contract keys, ?state= filters,
//   - GET /v1/leases lists ALL lease states (held + terminal) with the
//     contract keys, ?state= filters.

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/store"
)

func fpGet(t *testing.T, url string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var buf []byte
	b := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(b)
		buf = append(buf, b[:n]...)
		if err != nil {
			break
		}
	}
	return resp.StatusCode, buf
}

// ---------------------------------------------------------------- submit surface

func TestSubmitForeignPolicy(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	// explicit fit + margin (top-level).
	// (brief S edit: a real requirements dimension was added — zero-req
	// submits on the gpu queue are now rejected 400 by design.)
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1},
		"command":         []string{"true"},
		"submitter":       "fp",
		"foreign_policy":  "fit",
		"fit_margin_mb":   4096,
		"idempotency_key": "fp-fit",
	})
	if code != http.StatusOK {
		t.Fatalf("submit fit: status = %d, want 200 (%v)", code, m)
	}
	id := int64(m["id"].(float64))
	code, job := fpGet(t, ts.URL+"/v1/jobs/"+strconv.FormatInt(id, 10))
	if code != 200 {
		t.Fatalf("get job: %d", code)
	}
	var j map[string]any
	if err := json.Unmarshal(job, &j); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if j["foreign_policy"] != "fit" || j["fit_margin_mb"] != float64(4096) {
		t.Fatalf("job view = (%v, %v), want (fit, 4096)", j["foreign_policy"], j["fit_margin_mb"])
	}
	reqm, _ := j["requirements"].(map[string]any)
	if reqm == nil {
		t.Fatalf("requirements missing from job view: %v", j)
	}

	// defaults: no policy, no margin -> fit (default since brief R,
	// 2026-12-14) + 2048 surfaced.
	// (brief S edit: gpus:1 added — zero-req gpu-queue submits are 400 now.)
	code, m, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue": "gpu", "requirements": map[string]any{"gpus": 1}, "command": []string{"true"}, "submitter": "fp",
		"idempotency_key": "fp-default",
	})
	if code != 200 {
		t.Fatalf("submit default: status = %d (%v)", code, m)
	}
	_, job = fpGet(t, ts.URL+"/v1/jobs/"+strconv.FormatInt(int64(m["id"].(float64)), 10))
	j = nil
	if err := json.Unmarshal(job, &j); err != nil {
		t.Fatalf("decode default job: %v", err)
	}
	if j["foreign_policy"] != "fit" || j["fit_margin_mb"] != float64(2048) {
		t.Fatalf("default job view = (%v, %v), want (fit, 2048)", j["foreign_policy"], j["fit_margin_mb"])
	}
}

func TestSubmitForeignPolicyLegacyMapping(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	// legacy allow_foreign=true alone -> ignore.
	// (brief S edit: gpus:1 added — allow_foreign is not a requirement
	// dimension, so this body was an all-zero submit, now 400 by design.)
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue": "gpu", "command": []string{"true"}, "submitter": "fp",
		"requirements":    map[string]any{"gpus": 1, "allow_foreign": true},
		"idempotency_key": "fp-legacy",
	})
	if code != 200 {
		t.Fatalf("legacy submit: %d (%v)", code, m)
	}
	_, job := fpGet(t, ts.URL+"/v1/jobs/"+strconv.FormatInt(int64(m["id"].(float64)), 10))
	var j map[string]any
	if err := json.Unmarshal(job, &j); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if j["foreign_policy"] != "ignore" {
		t.Fatalf("allow_foreign legacy policy = %v, want ignore", j["foreign_policy"])
	}
	reqm, _ := j["requirements"].(map[string]any)
	if reqm["allow_foreign"] != true {
		t.Fatalf("requirements.allow_foreign = %v, want true still reflected", reqm["allow_foreign"])
	}

	// explicit policy wins when both are provided.
	// (brief S edit: gpus:1 added — allow_foreign alone is an all-zero
	// requirements submit, now 400 by design.)
	code, m, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue": "gpu", "command": []string{"true"}, "submitter": "fp",
		"requirements":    map[string]any{"gpus": 1, "allow_foreign": true},
		"foreign_policy":  "block",
		"idempotency_key": "fp-both",
	})
	if code != 200 {
		t.Fatalf("both submit: %d (%v)", code, m)
	}
	_, job = fpGet(t, ts.URL+"/v1/jobs/"+strconv.FormatInt(int64(m["id"].(float64)), 10))
	j = nil
	if err := json.Unmarshal(job, &j); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if j["foreign_policy"] != "block" {
		t.Fatalf("policy = %v, want block (explicit wins over allow_foreign)", j["foreign_policy"])
	}
}

func TestSubmitForeignPolicyRequirementsLevel(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// The SPA echoes foreign_policy/fit_margin_mb inside requirements too.
	// (brief S edit: gpus:1 added — the rest of this body was an all-zero
	// requirements submit, now 400 by design.)
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue": "gpu", "command": []string{"true"}, "submitter": "fp",
		"requirements": map[string]any{
			"gpus": 1, "foreign_policy": "fit", "fit_margin_mb": 1024,
		},
		"idempotency_key": "fp-reqlevel",
	})
	if code != 200 {
		t.Fatalf("requirements-level submit: %d (%v)", code, m)
	}
	_, job := fpGet(t, ts.URL+"/v1/jobs/"+strconv.FormatInt(int64(m["id"].(float64)), 10))
	var j map[string]any
	if err := json.Unmarshal(job, &j); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if j["foreign_policy"] != "fit" || j["fit_margin_mb"] != float64(1024) {
		t.Fatalf("requirements-level view = (%v, %v), want (fit, 1024)", j["foreign_policy"], j["fit_margin_mb"])
	}
}

func TestSubmitBadForeignPolicy400(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	// (brief S edit: gpus added so the 400 is the policy validation, not
	// the all-zero requirements guard firing first.)
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue": "gpu", "requirements": map[string]any{"gpus": 1}, "command": []string{"true"}, "submitter": "fp",
		"foreign_policy": "bogus",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("bad policy: status = %d, want 400 (%v)", code, m)
	}
	// and the requirements-level spelling
	code, m, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/jobs", map[string]any{
		"queue": "gpu", "command": []string{"true"}, "submitter": "fp",
		"requirements": map[string]any{"gpus": 1, "foreign_policy": "nope"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("bad req policy: status = %d, want 400 (%v)", code, m)
	}
}

// ---------------------------------------------------------------- list routes

func TestFenceListRoute(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	// active fence with an until, plus one that gets cleared.
	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/fences", map[string]any{
		"device_ids": []string{"h1:gpu0"}, "reason": "ws73 chain", "actor": "me",
		"until": float64(9999999999),
	})
	if code != 200 {
		t.Fatalf("fence set: %d (%v)", code, m)
	}
	activeID := int64(m["id"].(float64))
	code, m, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/fences", map[string]any{
		"device_ids": []string{"h1:gpu0"}, "reason": "done already", "actor": "me",
	})
	if code != 200 {
		t.Fatalf("fence set 2: %d (%v)", code, m)
	}
	clearID := int64(m["id"].(float64))
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/fences/"+strconv.FormatInt(clearID, 10)+"/clear", map[string]any{})
	if code != 200 {
		t.Fatalf("fence clear: %d", code)
	}

	code, body := fpGet(t, ts.URL+"/v1/fences")
	if code != 200 {
		t.Fatalf("GET /v1/fences: %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("fences not a JSON array: %s", body)
	}
	if len(rows) != 2 {
		t.Fatalf("fence rows = %d, want 2 (cleared history included)", len(rows))
	}
	byID := map[int64]map[string]any{}
	for _, r := range rows {
		byID[int64(r["id"].(float64))] = r
	}
	a := byID[activeID]
	if a == nil || a["state"] != "active" || a["reason"] != "ws73 chain" || a["actor"] != "me" {
		t.Fatalf("active fence row = %v", a)
	}
	devs, _ := a["device_ids"].([]any)
	if len(devs) != 1 || devs[0] != "h1:gpu0" {
		t.Fatalf("active fence device_ids = %v, want [h1:gpu0]", a["device_ids"])
	}
	if a["until"] != float64(9999999999) || a["created_at"] == nil {
		t.Fatalf("active fence until/created_at = (%v, %v)", a["until"], a["created_at"])
	}
	c := byID[clearID]
	if c == nil || c["state"] != "cleared" || c["cleared_at"] == nil {
		t.Fatalf("cleared fence row = %v", c)
	}

	// state filter: active only.
	code, body = fpGet(t, ts.URL+"/v1/fences?state=active")
	if code != 200 {
		t.Fatalf("GET fences?state=active: %d", code)
	}
	rows = nil
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) != 1 || int64(rows[0]["id"].(float64)) != activeID {
		t.Fatalf("active-filtered rows = %v (%v), want just the active fence", rows, err)
	}
}

func TestLeaseListRoute(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, m, _ := doJSON(t, http.MethodPost, ts.URL+"/v1/leases", map[string]any{
		"holder": "infer-srv", "device_ids": []string{"h1:gpu0"},
		"tags": []string{"interruptible"}, "expires_in_s": float64(3600),
	})
	if code != 200 {
		t.Fatalf("lease acquire: %d (%v)", code, m)
	}
	heldID := int64(m["id"].(float64))
	code, m, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/leases", map[string]any{
		"holder": "gone", "device_ids": []string{"h1:gpu0"},
	})
	if code != 200 {
		t.Fatalf("lease acquire 2: %d (%v)", code, m)
	}
	relID := int64(m["id"].(float64))
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/leases/"+strconv.FormatInt(relID, 10)+"/release", map[string]any{})
	if code != 200 {
		t.Fatalf("lease release: %d", code)
	}

	code, body := fpGet(t, ts.URL+"/v1/leases")
	if code != 200 {
		t.Fatalf("GET /v1/leases: %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("leases not a JSON array: %s", body)
	}
	if len(rows) != 2 {
		t.Fatalf("lease rows = %d, want 2 (ALL states incl. terminal)", len(rows))
	}
	byID := map[int64]map[string]any{}
	for _, r := range rows {
		byID[int64(r["id"].(float64))] = r
	}
	h := byID[heldID]
	if h == nil || h["state"] != "held" || h["holder"] != "infer-srv" {
		t.Fatalf("held lease row = %v", h)
	}
	tags, _ := h["tags"].([]any)
	if len(tags) != 1 || tags[0] != "interruptible" {
		t.Fatalf("held lease tags = %v, want [interruptible]", h["tags"])
	}
	if h["acquired_at"] == nil || h["expires_at"] == nil {
		t.Fatalf("held lease acquired_at/expires_at = (%v, %v), want stamped", h["acquired_at"], h["expires_at"])
	}
	if h["released_at"] != nil {
		t.Fatalf("held lease released_at = %v, want null", h["released_at"])
	}
	r := byID[relID]
	if r == nil || r["state"] != "released" || r["released_at"] == nil {
		t.Fatalf("released lease row = %v", r)
	}

	// state filter: held only.
	code, body = fpGet(t, ts.URL+"/v1/leases?state=held")
	if code != 200 {
		t.Fatalf("GET leases?state=held: %d", code)
	}
	rows = nil
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) != 1 || int64(rows[0]["id"].(float64)) != heldID {
		t.Fatalf("held-filtered rows = %v (%v), want just the held lease", rows, err)
	}
}

// ---------------------------------------------------------------- service level

func TestServiceForeignPolicyValidation(t *testing.T) {
	svc, _, _ := newAPIFixture(t)
	// (brief S edit: Requirements{GPUs:1} added to each submit below so
	// the assertions exercise the policy/margin validation instead of
	// the new all-zero requirements guard.)
	_, _, err := svc.SubmitJob(api.SubmitRequest{
		Queue: "gpu", Requirements: store.Requirements{GPUs: 1}, Command: []string{"true"}, ForeignPolicy: "wat",
		IdempotencyKey: "svc-bad",
	})
	if err == nil {
		t.Fatal("SubmitJob(bogus policy) error = nil, want enum validation error")
	}
	_, _, err = svc.SubmitJob(api.SubmitRequest{
		Queue: "gpu", Requirements: store.Requirements{GPUs: 1}, Command: []string{"true"}, ForeignPolicy: "fit",
		IdempotencyKey: "svc-fit",
	})
	if err != nil {
		t.Fatalf("SubmitJob(fit) error = %v, want nil", err)
	}
	// fit_margin_mb validation: negative rejected.
	_, _, err = svc.SubmitJob(api.SubmitRequest{
		Queue: "gpu", Requirements: store.Requirements{GPUs: 1}, Command: []string{"true"}, IdempotencyKey: "svc-neg",
		FitMarginMB: iptr64(-5),
	})
	if err == nil {
		t.Fatal("SubmitJob(negative fit_margin_mb) error = nil, want validation error")
	}
}

func iptr64(v int64) *int64 { return &v }
