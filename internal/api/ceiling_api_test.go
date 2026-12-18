package api_test

// ceiling_api_test.go (issue #7, api half): the submit-time
// usable-idle-free gate. A vram ask above every candidate card's usable
// idle free rejects with 400 quoting the ceiling; lint_override bypasses;
// a fleet whose occupancy verdicts are unknown (nil) never rejects.

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// newIdleProbedAPIFixture is newAPIFixture with an authoritative CLEAN
// occupancy verdict per device (ForeignPIDs empty slice => RegisterHost
// stamps last_probe_at, which the ceiling gate requires) and two cards:
// a 32768-total V100 idling at 30000 free, and a 12288-total 3060 idling
// at 11000 free (the issue #6 numbers).
func newIdleProbedAPIFixture(t *testing.T) (*api.Service, *httptest.Server) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tp := transport.NewFake()
	tp.SetProbe("h1", transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: cptr(32768), VRAMFreeMB: cptr(30000),
				ForeignPIDs: []transport.ForeignProcess{}},
			{Key: "gpu1", Model: "RTX 3060", Runtime: "cuda",
				VRAMTotalMB: cptr(12288), VRAMFreeMB: cptr(11000),
				ForeignPIDs: []transport.ForeignProcess{}},
		},
		CPUCores:   16,
		MemTotalMB: 65536,
	}, nil)

	sched := scheduler.New(st, tp, scheduler.Options{
		ProbeIntervalS: 60, PollIntervalS: 1, GraceTermS: 1, Backfill: true,
	})
	if err := sched.RegisterHost(store.Host{
		Name: "h1", SSHTarget: "agent@h1", SSHPort: 22,
		ProbeIntervalS: 60, State: "up",
	}); err != nil {
		t.Fatalf("RegisterHost(h1): %v", err)
	}
	svc := api.NewService(st, sched)
	srv := api.NewServer(svc, "127.0.0.1:0")
	ts := httptest.NewServer(srv.Handler)
	t.Cleanup(ts.Close)
	return svc, ts
}

func cptr(v int64) *int64 { return &v }

// ceilingSubmit posts a gpu submit with the given vram_each_mb.
func ceilingSubmit(t *testing.T, ts *httptest.Server, key string, vram int64, override bool) (int, map[string]any) {
	t.Helper()
	req := map[string]any{"gpus": 1, "vram_each_mb": vram}
	body := map[string]any{
		"idempotency_key": key,
		"queue":           "gpu",
		"requirements":    req,
		"command":         []string{"bash", "-lc", "echo hi"},
		"submitter":       "ceiling-test",
	}
	if override {
		body["lint_override"] = true
	}
	return postJSON(t, ts.URL+"/v1/jobs", body)
}

func TestSubmitCeilingRejectsImpossibleAsk(t *testing.T) {
	_, ts := newIdleProbedAPIFixture(t)

	// 40000 exceeds every card's usable ceiling (best 30000).
	code, m := ceilingSubmit(t, ts, "ceiling-over", 40000, false)
	if code != http.StatusBadRequest {
		t.Fatalf("over-ceiling submit: status = %d, want 400 (body %v)", code, m)
	}
	errStr, _ := m["error"].(string)
	if !strings.Contains(errStr, "submit lint") || !strings.Contains(errStr, "30000MB") {
		t.Fatalf("error %q must be a submit-lint naming the ceiling (30000MB)", errStr)
	}
	// lint_override bypasses, like the model-size CRITICAL path.
	code, m = ceilingSubmit(t, ts, "ceiling-over-ov", 40000, true)
	if code != http.StatusOK {
		t.Fatalf("lint_override over-ceiling: status = %d, want 200 (body %v)", code, m)
	}
}

func TestSubmitCeilingAllowsWithinIdleFree(t *testing.T) {
	_, ts := newIdleProbedAPIFixture(t)

	// 11000 == the 3060 idle free and under the 30000 fleet ceiling:
	// created normally, no lint event expected (model-free command).
	code, m := ceilingSubmit(t, ts, "ceiling-ok", 11000, false)
	if code != http.StatusOK {
		t.Fatalf("within-ceiling submit: status = %d, want 200 (body %v)", code, m)
	}
	idF, _ := m["id"].(float64)
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+strconv.FormatInt(int64(idF), 10))
	if ev := findEvent(job, "store_decision", "lint"); ev != nil {
		t.Errorf("within-ceiling submit recorded a lint event: %v", ev)
	}
}

func TestSubmitCeilingAbstainsOnUnknownOccupancy(t *testing.T) {
	// The stock api fixture scripts NO occupancy verdict (nil = never
	// authoritatively probed): the gate must abstain and let the 40000
	// submit through to the scheduler (historical behavior).
	_, ts, _ := newAPIFixture(t)
	code, m := ceilingSubmit(t, ts, "ceiling-unknown", 40000, false)
	if code != http.StatusOK {
		t.Fatalf("unknown-occupancy over-ceiling submit: status = %d, want 200 (body %v)", code, m)
	}
}
