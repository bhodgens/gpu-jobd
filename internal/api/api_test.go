// Package api_test is the 00T contract-test gate for internal/api (gate
// rows F11). Tests drive api.NewServer via httptest over an :memory:
// store, the Fake transport, and a real scheduler, pinning the routes,
// verbs, status codes, and snake_case JSON shapes of docs/api.md.
//
// This file intentionally fails to compile (RED: api.NewService /
// api.NewServer / api.SubmitRequest undefined) until leaf
// 01-http-server.md lands the api package.
package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// newAPIFixture builds the whole broker stack in memory:
//
//	store.Open(":memory:") -> transport.NewFake -> SetProbe (BEFORE
//	RegisterHost: the scheduler probes once at registration) ->
//	scheduler.New -> RegisterHost("h1": 1x 32GB GPU) -> api.NewService ->
//	api.NewServer -> httptest.NewServer.
//
// It returns the service (for direct scheduler loop calls: AdmitOnce /
// PollOnce), the HTTP test server, and the Fake transport handle.
func newAPIFixture(t *testing.T) (*api.Service, *httptest.Server, *transport.Fake) {
	t.Helper()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tp := transport.NewFake()
	vramTotal := int64(32768)
	vramFree := int64(32768)
	// SetProbe must precede RegisterHost: RegisterHost probes immediately
	// and upserts the inventory it finds.
	tp.SetProbe("h1", transport.DeviceInventory{
		Devices: []transport.DeviceReport{{
			Key:         "gpu0",
			Model:       "V100",
			Runtime:     "cuda",
			VRAMTotalMB: &vramTotal,
			VRAMFreeMB:  &vramFree,
		}},
		CPUCores:   16,
		MemTotalMB: 65536,
	}, nil)

	sched := scheduler.New(st, tp, scheduler.Options{
		ProbeIntervalS: 60,
		PollIntervalS:  1,
		GraceTermS:     1,
		Backfill:       true,
	})
	if err := sched.RegisterHost(store.Host{
		Name:           "h1",
		SSHTarget:      "agent@h1",
		SSHPort:        22,
		Tags:           []string{"v100-or-better"},
		ProbeIntervalS: 60,
	}); err != nil {
		t.Fatalf("RegisterHost(h1): %v", err)
	}

	svc := api.NewService(st, sched)
	srv := api.NewServer(svc, "127.0.0.1:0")
	ts := httptest.NewServer(srv.Handler)
	t.Cleanup(ts.Close)
	return svc, ts, tp
}

// ---------------------------------------------------------------- helpers

func submitBody(idemKey string) map[string]any {
	est := int64(1800)
	return map[string]any{
		"idempotency_key": idemKey,
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "vram_each_mb": 16000},
		"command":         []string{"bash", "-lc", "echo hi"},
		"est_duration_s":  est,
		"priority":        "normal",
		"submitter":       "hermes-session-sa-1",
	}
}

func doJSON(t *testing.T, method, url string, body any) (int, map[string]any, []byte) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw := new(bytes.Buffer)
	if _, err := raw.ReadFrom(resp.Body); err != nil {
		t.Fatalf("%s %s: read body: %v", method, url, err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw.Bytes(), &m) // error paths may be non-JSON; callers check
	return resp.StatusCode, m, raw.Bytes()
}

func postJSON(t *testing.T, url string, body any) (int, map[string]any) {
	t.Helper()
	code, m, _ := doJSON(t, http.MethodPost, url, body)
	return code, m
}

func getJSON(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	code, m, _ := doJSON(t, http.MethodGet, url, nil)
	return code, m
}

func getList(t *testing.T, url string) (int, []map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var items []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		t.Fatalf("GET %s: decode list: %v", url, err)
	}
	return resp.StatusCode, items
}

func wantCode(t *testing.T, where string, got, want int) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: status = %d, want %d", where, got, want)
	}
}

func want4xx(t *testing.T, where string, got int) {
	t.Helper()
	if got < 400 || got > 499 {
		t.Fatalf("%s: status = %d, want 4xx", where, got)
	}
}

func idOf(t *testing.T, m map[string]any, where string) int64 {
	t.Helper()
	v, ok := m["id"]
	if !ok {
		t.Fatalf("%s: response missing \"id\": %v", where, m)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("%s: \"id\" = %v (%T), want number", where, v, v)
	}
	return int64(f)
}

// submitOK posts a valid submit body and returns the new job id.
func submitOK(t *testing.T, tsURL, key string) int64 {
	t.Helper()
	code, m := postJSON(t, tsURL+"/v1/jobs", submitBody(key))
	wantCode(t, "POST /v1/jobs ("+key+")", code, http.StatusOK)
	return idOf(t, m, "submit "+key)
}

// ---------------------------------------------------------------- T1 / F11

// TestSubmitIdempotent: T1. POST /v1/jobs with a valid body -> 200 + id;
// the same idempotency_key again -> 200 duplicate:true with the SAME id;
// GET /v1/jobs/{id} returns the JobView with snake_case fields; unknown
// ids are a 404 with an {"error": ...} body.
func TestSubmitIdempotent(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, first := postJSON(t, ts.URL+"/v1/jobs", submitBody("bench-gptq-nightly-2026-12-10"))
	wantCode(t, "POST /v1/jobs (first)", code, http.StatusOK)
	id := idOf(t, first, "first submit")
	if id <= 0 {
		t.Fatalf("first submit: id = %d, want > 0", id)
	}

	// Duplicate idempotency_key: 200, duplicate:true, same id.
	code, dup := postJSON(t, ts.URL+"/v1/jobs", submitBody("bench-gptq-nightly-2026-12-10"))
	wantCode(t, "POST /v1/jobs (duplicate)", code, http.StatusOK)
	if v, ok := dup["duplicate"].(bool); !ok || !v {
		t.Fatalf("duplicate submit: duplicate = %v (%T), want true", dup["duplicate"], dup["duplicate"])
	}
	if idOf(t, dup, "duplicate submit") != id {
		t.Fatalf("duplicate submit: id = %d, want original %d", idOf(t, dup, "duplicate submit"), id)
	}

	// GET /v1/jobs/{id}: JobView with snake_case field names.
	code, job := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, id))
	wantCode(t, "GET /v1/jobs/{id}", code, http.StatusOK)
	for _, field := range []string{"id", "idempotency_key", "queue", "state", "submitter"} {
		if _, ok := job[field]; !ok {
			t.Fatalf("GET /v1/jobs/%d: missing snake_case field %q in %v", id, field, job)
		}
	}
	if job["idempotency_key"] != "bench-gptq-nightly-2026-12-10" {
		t.Fatalf("idempotency_key = %v, want %q", job["idempotency_key"], "bench-gptq-nightly-2026-12-10")
	}
	if job["queue"] != "gpu" {
		t.Fatalf("queue = %v, want %q", job["queue"], "gpu")
	}
	if job["state"] != "queued" {
		t.Fatalf("state = %v, want %q", job["state"], "queued")
	}
	if job["submitter"] != "hermes-session-sa-1" {
		t.Fatalf("submitter = %v, want %q", job["submitter"], "hermes-session-sa-1")
	}

	// Unknown id: 404 with {"error": "..."}.
	code, errBody, _ := doJSON(t, http.MethodGet, ts.URL+"/v1/jobs/99999", nil)
	wantCode(t, "GET /v1/jobs/99999", code, http.StatusNotFound)
	if s, ok := errBody["error"].(string); !ok || s == "" {
		t.Fatalf("404 body: error = %v, want non-empty string", errBody["error"])
	}
}

// TestListJobs: T1. GET /v1/jobs with state/queue filters returns the
// matching jobs in FIFO order with snake_case fields.
func TestListJobs(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	j1 := submitOK(t, ts.URL, "list-key-1")
	j2 := submitOK(t, ts.URL, "list-key-2")

	// Unfiltered: both jobs, FIFO order (submit order).
	code, all := getList(t, ts.URL+"/v1/jobs")
	wantCode(t, "GET /v1/jobs", code, http.StatusOK)
	if len(all) != 2 {
		t.Fatalf("GET /v1/jobs: len = %d, want 2", len(all))
	}
	if idOf(t, all[0], "list[0]") != j1 || idOf(t, all[1], "list[1]") != j2 {
		t.Fatalf("list order = [%d, %d], want FIFO [%d, %d]",
			idOf(t, all[0], "list[0]"), idOf(t, all[1], "list[1]"), j1, j2)
	}

	// state+queue filter: both queued in queue gpu.
	code, queued := getList(t, ts.URL+"/v1/jobs?state=queued&queue=gpu")
	wantCode(t, "GET /v1/jobs?state=queued&queue=gpu", code, http.StatusOK)
	if len(queued) != 2 {
		t.Fatalf("queued list: len = %d, want 2", len(queued))
	}
	for i, j := range queued {
		if j["state"] != "queued" {
			t.Fatalf("queued[%d]: state = %v, want queued", i, j["state"])
		}
		if _, ok := j["idempotency_key"]; !ok {
			t.Fatalf("queued[%d]: missing snake_case \"idempotency_key\": %v", i, j)
		}
	}

	// Filter that matches nothing: empty list, 200.
	code, none := getList(t, ts.URL+"/v1/jobs?state=running")
	wantCode(t, "GET /v1/jobs?state=running", code, http.StatusOK)
	if len(none) != 0 {
		t.Fatalf("running list: len = %d, want 0", len(none))
	}
}

// ---------------------------------------------------------------- T2 / F11

// TestMoveEndpoint: T2. POST /v1/jobs/{id}/move {"position":1} -> 200 and
// a job_reordered event recording the actor; moving an unknown job is 4xx.
func TestMoveEndpoint(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	j1 := submitOK(t, ts.URL, "move-key-1")
	j2 := submitOK(t, ts.URL, "move-key-2")
	_ = j1 // RED-gate reservation; F11 consumes j2 only (leaf 00T)

	code, _ := postJSON(t, fmt.Sprintf("%s/v1/jobs/%d/move", ts.URL, j2),
		map[string]any{"position": 1, "actor": "hermes-test"})
	wantCode(t, "POST /v1/jobs/{id}/move", code, http.StatusOK)

	// The move is event-logged with the actor (docs: Conventions).
	code, job := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, j2))
	wantCode(t, "GET moved job", code, http.StatusOK)
	events, ok := job["events"].([]any)
	if !ok || len(events) == 0 {
		t.Fatalf("moved job has no events array: %v", job)
	}
	found := false
	for _, e := range events {
		ev, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if ev["type"] == "job_reordered" && ev["actor"] == "hermes-test" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no job_reordered event with actor %q in %v", "hermes-test", events)
	}

	// j1 was pushed back; its FIFO order must reflect the manual move.
	_, list := getList(t, ts.URL+"/v1/jobs?state=queued&queue=gpu")
	if len(list) != 2 || idOf(t, list[0], "queue[0]") != j2 {
		t.Fatalf("queue after move: want j2 first, got %v", list)
	}

	// Unknown job: 4xx.
	code, _ = postJSON(t, fmt.Sprintf("%s/v1/jobs/424242/move", ts.URL),
		map[string]any{"position": 1, "actor": "hermes-test"})
	want4xx(t, "move unknown job", code)
}

// TestCancelEndpoint: T2. Cancel of a queued job removes it
// (state canceled); cancel of a running job delivers a signal through the
// Fake transport (the fake job finishes with exit 128+SIGTERM=143).
func TestCancelEndpoint(t *testing.T) {
	ctx := context.Background()
	svc, ts, tp := newAPIFixture(t)

	submitOK(t, ts.URL, "cancel-run-key")
	now := time.Now().Unix()
	ids, err := svc.Sched.AdmitOnce(ctx, now)
	if err != nil {
		t.Fatalf("AdmitOnce: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("AdmitOnce = %v, want 1 job", ids)
	}
	if err := svc.Sched.PollOnce(ctx, now); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	// The single device admits one job at a time (max concurrency 1), so
	// the front of the queue is the running job.
	_, list := getList(t, ts.URL+"/v1/jobs?state=running")
	if len(list) != 1 {
		t.Fatalf("running list: len = %d, want 1", len(list))
	}
	j1 := idOf(t, list[0], "running job")
	code, run := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, j1))
	wantCode(t, "GET running job", code, http.StatusOK)
	if run["state"] != "running" {
		t.Fatalf("state = %v, want running", run["state"])
	}
	pidF, ok := run["remote_pid"].(float64)
	if !ok {
		t.Fatalf("running job missing \"remote_pid\": %v", run)
	}
	pid := int(pidF)

	j2 := submitOK(t, ts.URL, "cancel-queued-key")

	// Queued cancel: removed from the queue.
	code, _ = postJSON(t, fmt.Sprintf("%s/v1/jobs/%d/cancel", ts.URL, j2),
		map[string]any{"actor": "hermes-test"})
	wantCode(t, "POST cancel (queued)", code, http.StatusOK)
	code, q := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, j2))
	wantCode(t, "GET canceled queued job", code, http.StatusOK)
	if q["state"] != "canceled" {
		t.Fatalf("queued cancel: state = %v, want canceled", q["state"])
	}

	// Running cancel: the Fake must see the TERM signal - the fake job
	// ends with the shell convention status 128+15 = 143.
	code, _ = postJSON(t, fmt.Sprintf("%s/v1/jobs/%d/cancel", ts.URL, j1),
		map[string]any{"actor": "hermes-test"})
	wantCode(t, "POST cancel (running)", code, http.StatusOK)

	rt, err := tp.Poll(ctx, transport.HostRef{Name: "h1", SSHTarget: "agent@h1", Port: 22}, pid, "")
	if err != nil {
		t.Fatalf("Fake Poll after cancel: %v", err)
	}
	if rt.Status != "exited" || rt.ExitCode == nil || *rt.ExitCode != 143 {
		t.Fatalf("after cancel: Fake Poll = %+v, want exited with code 143 (SIGTERM)", rt)
	}

	// The broker side settles to a terminal state after one poll pass.
	if err := svc.Sched.PollOnce(ctx, now); err != nil {
		t.Fatalf("PollOnce after cancel: %v", err)
	}
	code, done := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, j1))
	wantCode(t, "GET canceled running job", code, http.StatusOK)
	if done["state"] != "canceled" && done["state"] != "failed" {
		t.Fatalf("running cancel: state = %v, want canceled (or failed)", done["state"])
	}
}

// TestWhyEndpoint: T2. GET /v1/jobs/{id}/why returns {"reason": ...} for a
// job the scheduler refused to admit; unknown ids are 4xx.
func TestWhyEndpoint(t *testing.T) {
	ctx := context.Background()
	svc, ts, _ := newAPIFixture(t)

	// A job nothing in the fleet can fit: admission is refused and the
	// refusal reason is recorded for why.
	body := submitBody("why-unfit-key")
	body["requirements"] = map[string]any{"gpus": 1, "vram_each_mb": 64000}
	body["est_duration_s"] = int64(600)
	code, m := postJSON(t, ts.URL+"/v1/jobs", body)
	wantCode(t, "POST /v1/jobs (unfit)", code, http.StatusOK)
	id := idOf(t, m, "unfit submit")

	if _, err := svc.Sched.AdmitOnce(ctx, time.Now().Unix()); err != nil {
		t.Fatalf("AdmitOnce: %v", err)
	}

	code, why := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d/why", ts.URL, id))
	wantCode(t, "GET /v1/jobs/{id}/why", code, http.StatusOK)
	reason, ok := why["reason"].(string)
	if !ok || reason == "" {
		t.Fatalf("why: reason = %v (%T), want non-empty string", why["reason"], why["reason"])
	}

	code, _ = getJSON(t, ts.URL+"/v1/jobs/424242/why")
	want4xx(t, "why unknown job", code)
}

// TestEstimateEndpoint: T2. GET /v1/jobs/{id}/estimate returns the
// estimate shape of docs/api.md: position, queue_depth, blockers,
// projected_start (snake_case keys, blockers an array/null).
func TestEstimateEndpoint(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	j1 := submitOK(t, ts.URL, "est-key-1")
	submitOK(t, ts.URL, "est-key-2")

	code, est := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d/estimate", ts.URL, j1))
	wantCode(t, "GET /v1/jobs/{id}/estimate", code, http.StatusOK)
	for _, field := range []string{"position", "queue_depth", "blockers", "projected_start"} {
		if _, ok := est[field]; !ok {
			t.Fatalf("estimate: missing key %q in %v", field, est)
		}
	}
	if _, ok := est["position"].(float64); !ok {
		t.Fatalf("estimate: position = %v (%T), want number", est["position"], est["position"])
	}
	if _, ok := est["queue_depth"].(float64); !ok {
		t.Fatalf("estimate: queue_depth = %v (%T), want number", est["queue_depth"], est["queue_depth"])
	}
	switch b := est["blockers"].(type) {
	case []any:
		for i, item := range b {
			if _, ok := item.(map[string]any); !ok {
				t.Fatalf("estimate: blockers[%d] = %v, want object", i, item)
			}
		}
	case nil:
		// null blockers allowed when nothing blocks
	default:
		t.Fatalf("estimate: blockers = %v (%T), want array or null", b, b)
	}

	code, _ = getJSON(t, ts.URL+"/v1/jobs/424242/estimate")
	want4xx(t, "estimate unknown job", code)
}

// ---------------------------------------------------------------- T3 / F11

// TestLeaseLifecycle: T3. POST /v1/leases -> id; renew -> 200; release ->
// 200; unknown lease ops are 4xx.
func TestLeaseLifecycle(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/leases", map[string]any{
		"holder":     "inf-server",
		"device_ids": []string{"h1:gpu0"},
		"tags":       []string{"interruptible"},
	})
	wantCode(t, "POST /v1/leases", code, http.StatusOK)
	leaseID := idOf(t, m, "lease acquire")
	if leaseID <= 0 {
		t.Fatalf("lease acquire: id = %d, want > 0", leaseID)
	}

	code, _ = postJSON(t, fmt.Sprintf("%s/v1/leases/%d/renew", ts.URL, leaseID), nil)
	wantCode(t, "POST /v1/leases/{id}/renew", code, http.StatusOK)

	code, _ = postJSON(t, fmt.Sprintf("%s/v1/leases/%d/release", ts.URL, leaseID), nil)
	wantCode(t, "POST /v1/leases/{id}/release", code, http.StatusOK)

	code, _ = postJSON(t, fmt.Sprintf("%s/v1/leases/424242/release", ts.URL), nil)
	want4xx(t, "release unknown lease", code)
}

// TestFenceEndpoint: T3. POST /v1/fences -> id; GET /v1/devices shows the
// fenced flag while active and its absence after clear.
func TestFenceEndpoint(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/fences", map[string]any{
		"device_ids": []string{"h1:gpu0"},
		"reason":     "ws73 chain owns GPU0",
		"actor":      "hermes-test",
	})
	wantCode(t, "POST /v1/fences", code, http.StatusOK)
	fenceID := idOf(t, m, "fence set")
	if fenceID <= 0 {
		t.Fatalf("fence set: id = %d, want > 0", fenceID)
	}

	// While the fence is active the device shows fenced:true.
	code, devices := getList(t, ts.URL+"/v1/devices")
	wantCode(t, "GET /v1/devices", code, http.StatusOK)
	fenced := false
	for _, d := range devices {
		if d["ext_id"] == "h1:gpu0" {
			if v, ok := d["fenced"].(bool); ok && v {
				fenced = true
			}
		}
	}
	if !fenced {
		t.Fatalf("GET /v1/devices: h1:gpu0 not fenced:true in %v", devices)
	}

	code, _ = postJSON(t, fmt.Sprintf("%s/v1/fences/%d/clear", ts.URL, fenceID), nil)
	wantCode(t, "POST /v1/fences/{id}/clear", code, http.StatusOK)

	code, devices = getList(t, ts.URL+"/v1/devices")
	wantCode(t, "GET /v1/devices (after clear)", code, http.StatusOK)
	for _, d := range devices {
		if d["ext_id"] == "h1:gpu0" {
			if v, ok := d["fenced"].(bool); ok && v {
				t.Fatalf("device still fenced after clear: %v", d)
			}
		}
	}
}

// TestEventsInJobView: T3. GET /v1/jobs/{id} includes the event log after
// actions, with actors recorded (docs: Conventions).
func TestEventsInJobView(t *testing.T) {
	_, ts, _ := newAPIFixture(t)

	j1 := submitOK(t, ts.URL, "events-key-1")
	j2 := submitOK(t, ts.URL, "events-key-2")
	_ = j1 // RED-gate reservation; F11 consumes j2 only (leaf 00T)

	code, _ := postJSON(t, fmt.Sprintf("%s/v1/jobs/%d/move", ts.URL, j2),
		map[string]any{"position": 1, "actor": "hermes-test"})
	wantCode(t, "POST move", code, http.StatusOK)

	code, job := getJSON(t, fmt.Sprintf("%s/v1/jobs/%d", ts.URL, j1))
	wantCode(t, "GET job with events", code, http.StatusOK)
	events, ok := job["events"].([]any)
	if !ok || len(events) == 0 {
		t.Fatalf("job view has no events after actions: %v", job)
	}
	for _, e := range events {
		ev, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("event entry is not an object: %v", e)
		}
		for _, field := range []string{"type", "ts", "actor"} {
			if _, ok := ev[field]; !ok {
				t.Fatalf("event missing snake_case field %q: %v", field, ev)
			}
		}
	}
}
