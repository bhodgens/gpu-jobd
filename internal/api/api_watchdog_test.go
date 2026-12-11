// api_watchdog_test.go extends the api gate suite (api_test.go, untouched)
// with the brief-D surface: POST /v1/jobs watchdog fields (deadline_s,
// stall_after_s, requirements.allow_foreign), POST /v1/jobs/{id}/beat,
// device foreign-occupancy view fields, POST /v1/devices/{ext_id}/config,
// and lease TTL via expires_in_s.
package api_test

import (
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

// newWatchdogFixture builds the same broker stack as newAPIFixture but
// also hands back the store so tests can seed probe-side state directly
// (MarkDeviceForeign) without a Fake probe rewrite.
func newWatchdogFixture(t *testing.T) (*api.Service, *httptest.Server, store.Store) {
	t.Helper()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tp := transport.NewFake()
	vramTotal := int64(32768)
	vramFree := int64(32768)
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
	ts := httptest.NewServer(api.NewServer(svc, "127.0.0.1:0").Handler)
	t.Cleanup(ts.Close)
	return svc, ts, st
}

// TestSubmitWatchdogFields: deadline_s / stall_after_s / allow_foreign
// round-trip through POST /v1/jobs into the job view.
func TestSubmitWatchdogFields(t *testing.T) {
	_, ts, _ := newWatchdogFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "wd-submit-1",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "vram_each_mb": 16000, "allow_foreign": true},
		"command":         []string{"bash", "-lc", "echo hi"},
		"est_duration_s":  600,
		"deadline_s":      60,
		"stall_after_s":   30,
		"submitter":       "wd-test",
	})
	wantCode(t, "POST /v1/jobs (watchdog fields)", code, http.StatusOK)
	id := idOf(t, m, "wd submit")

	code, job := getJSON(t, ts.URL+"/v1/jobs/"+fmt.Sprint(id))
	wantCode(t, "GET /v1/jobs/{id}", code, http.StatusOK)
	if job["deadline_s"] != float64(60) {
		t.Fatalf("deadline_s = %v, want 60", job["deadline_s"])
	}
	if job["stall_after_s"] != float64(30) {
		t.Fatalf("stall_after_s = %v, want 30", job["stall_after_s"])
	}
	req, _ := job["requirements"].(map[string]any)
	if req["allow_foreign"] != true {
		t.Fatalf("requirements.allow_foreign = %v, want true (job: %v)", req["allow_foreign"], job)
	}
}

// TestBeatEndpoint: POST /v1/jobs/{id}/beat -> {ok:true} + audit event;
// unknown job -> 404.
func TestBeatEndpoint(t *testing.T) {
	_, ts, st := newWatchdogFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/jobs", map[string]any{
		"idempotency_key": "wd-beat-1",
		"queue":           "gpu",
		"requirements":    map[string]any{"gpus": 1, "vram_each_mb": 16000},
		"command":         []string{"bash", "-lc", "echo hi"},
		"submitter":       "wd-test",
	})
	wantCode(t, "POST /v1/jobs (beat seed)", code, http.StatusOK)
	id := idOf(t, m, "beat seed")

	code, resp := postJSON(t, ts.URL+"/v1/jobs/"+fmt.Sprint(id)+"/beat", map[string]any{"actor": "wd-test"})
	wantCode(t, "POST /v1/jobs/{id}/beat", code, http.StatusOK)
	if resp["ok"] != true {
		t.Fatalf("beat response ok = %v, want true (%v)", resp["ok"], resp)
	}

	// last_beat_at is stamped on the job view.
	code, job := getJSON(t, ts.URL+"/v1/jobs/"+fmt.Sprint(id))
	wantCode(t, "GET job after beat", code, http.StatusOK)
	if v, ok := job["last_beat_at"].(float64); !ok || v <= 0 {
		t.Fatalf("last_beat_at = %v, want positive unix ts", job["last_beat_at"])
	}

	// The beat is audited as a store_decision event with action=beat.
	events, err := st.EventsFor("job", id)
	if err != nil {
		t.Fatalf("EventsFor: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Type == "store_decision" && e.Detail["action"] == "beat" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no store_decision action=beat event in %v", events)
	}

	// Unknown job: 404.
	code, _ = postJSON(t, ts.URL+"/v1/jobs/424242/beat", map[string]any{})
	wantCode(t, "POST /v1/jobs/424242/beat", code, http.StatusNotFound)
}

// TestDeviceOccupancyAndConfig: GET /v1/devices carries foreign_occupied /
// foreign_pids / max_concurrent / tags, and POST /v1/devices/{ext_id}/config
// updates the operator config (404 on unknown ext id).
func TestDeviceOccupancyAndConfig(t *testing.T) {
	_, ts, st := newWatchdogFixture(t)

	now := time.Now().UTC().Unix()
	if err := st.MarkDeviceForeign("h1:gpu0", true, "31337 python", now); err != nil {
		t.Fatalf("MarkDeviceForeign: %v", err)
	}

	code, devices := getList(t, ts.URL+"/v1/devices")
	wantCode(t, "GET /v1/devices (occupancy)", code, http.StatusOK)
	var gpu0 map[string]any
	for _, d := range devices {
		if d["ext_id"] == "h1:gpu0" {
			gpu0 = d
		}
	}
	if gpu0 == nil {
		t.Fatalf("h1:gpu0 missing from %v", devices)
	}
	if gpu0["foreign_occupied"] != true {
		t.Fatalf("foreign_occupied = %v, want true", gpu0["foreign_occupied"])
	}
	if gpu0["foreign_pids"] != "31337 python" {
		t.Fatalf("foreign_pids = %v, want %q", gpu0["foreign_pids"], "31337 python")
	}
	if gpu0["max_concurrent"] != float64(1) {
		t.Fatalf("max_concurrent = %v, want 1 (default)", gpu0["max_concurrent"])
	}
	if _, ok := gpu0["tags"].([]any); !ok {
		t.Fatalf("tags not a JSON array: %v", gpu0["tags"])
	}

	// Operator config update.
	code, resp := postJSON(t, ts.URL+"/v1/devices/h1:gpu0/config", map[string]any{
		"max_concurrent": 4,
		"tags":           []string{"fast", "shared"},
		"actor":          "wd-test",
	})
	wantCode(t, "POST /v1/devices/{ext_id}/config", code, http.StatusOK)
	if resp["ok"] != true {
		t.Fatalf("device config ok = %v", resp["ok"])
	}

	code, devices = getList(t, ts.URL+"/v1/devices")
	wantCode(t, "GET /v1/devices (after config)", code, http.StatusOK)
	for _, d := range devices {
		if d["ext_id"] != "h1:gpu0" {
			continue
		}
		if d["max_concurrent"] != float64(4) {
			t.Fatalf("max_concurrent after config = %v, want 4", d["max_concurrent"])
		}
		tags, _ := d["tags"].([]any)
		if len(tags) != 2 || tags[0] != "fast" || tags[1] != "shared" {
			t.Fatalf("tags after config = %v, want [fast shared]", d["tags"])
		}
	}

	// Unknown ext id -> 404.
	code, _ = postJSON(t, ts.URL+"/v1/devices/h1:nogpu/config", map[string]any{"max_concurrent": 2})
	wantCode(t, "POST device config unknown", code, http.StatusNotFound)
}

// TestLeaseExpiresInS: POST /v1/leases with expires_in_s stamps expires_at
// on the stored lease and echoes it; without the field, expires_at is null.
func TestLeaseExpiresInS(t *testing.T) {
	_, ts, st := newWatchdogFixture(t)

	code, m := postJSON(t, ts.URL+"/v1/leases", map[string]any{
		"holder":       "wd-holder",
		"device_ids":   []string{"h1:gpu0"},
		"expires_in_s": 120,
	})
	wantCode(t, "POST /v1/leases (expires_in_s)", code, http.StatusOK)
	lid, ok := m["id"].(float64)
	if !ok || lid <= 0 {
		t.Fatalf("lease id missing: %v", m)
	}
	exp, ok := m["expires_at"].(float64)
	if !ok || exp <= float64(time.Now().UTC().Unix()) {
		t.Fatalf("expires_at = %v, want future unix ts", m["expires_at"])
	}

	leases, err := st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases: %v", err)
	}
	found := false
	for _, l := range leases {
		if l.ID == int64(lid) {
			found = true
			if l.ExpiresAt == nil || *l.ExpiresAt <= 0 {
				t.Fatalf("stored lease %d ExpiresAt = %v, want set", l.ID, l.ExpiresAt)
			}
		}
	}
	if !found {
		t.Fatalf("lease %d not active", int64(lid))
	}

	// No TTL requested -> expires_at null in the response.
	code, m = postJSON(t, ts.URL+"/v1/leases", map[string]any{
		"holder":     "wd-holder-2",
		"device_ids": []string{"h1:gpu0"},
	})
	wantCode(t, "POST /v1/leases (no ttl)", code, http.StatusOK)
	if m["expires_at"] != nil {
		t.Fatalf("expires_at = %v, want null when expires_in_s absent", m["expires_at"])
	}
}
