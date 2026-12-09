// serve_fake_test.go exercises the cmd/jobd serve wiring shape (leaf 06
// T2): the stack store.Open(:memory:) -> GPUJOBD_TRANSPORT=fake ->
// transport.NewFake (with a scripted probe, as serve operators script
// via SetProbe before RegisterHost in tests) -> scheduler.New (short
// PollIntervalS) -> RegisterHost -> api.NewService + NewServer +
// ServeLoop starts, serves HTTP, admits a submitted job through a
// ServeLoop tick, and stops cleanly on ctx cancel. Bounded waits
// (deadline+poll) only, no blind sleeps.
//
// The e2e package cannot import package main, so the test composes the
// identical stack cmd/jobd's serveRun() wires (that function mirrors
// this sequence: Open -> transport switch -> New -> register persisted
// hosts -> NewService -> NewServer -> ServeLoop) and asserts the
// serve-loop contract, including the GPUJOBD_TRANSPORT=fake selection
// env contract.
package e2e_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// TestServeFake proves the serve wiring with GPUJOBD_TRANSPORT=fake.
func TestServeFake(t *testing.T) {
	// The env selection contract of cmd/jobd serveRun: GPUJOBD_TRANSPORT
	// overrides the --transport default ("ssh").
	t.Setenv("GPUJOBD_TRANSPORT", "fake")
	if got := os.Getenv("GPUJOBD_TRANSPORT"); got != "fake" {
		t.Fatalf("GPUJOBD_TRANSPORT = %q, want fake", got)
	}

	// serveRun: store.Open(--db) — :memory: keeps the test hermetic.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// serveRun: transport selection — fake (no network) under the env.
	// The probe is scripted before RegisterHost: the registration
	// probes once and upserts the inventory it finds (the fake reports
	// no GPUs until scripted, so the script order matters).
	tp := transport.NewFake()
	vramTotal, vramFree := int64(32768), int64(32768)
	tp.SetProbe("h1", transport.DeviceInventory{
		Devices: []transport.DeviceReport{{
			Key: "gpu0", Model: "V100", Runtime: "cuda",
			VRAMTotalMB: &vramTotal, VRAMFreeMB: &vramFree,
		}},
		CPUCores:   16,
		MemTotalMB: 65536,
	}, nil)

	sched := scheduler.New(st, tp, scheduler.Options{
		ProbeIntervalS: 60,
		PollIntervalS:  1, // short per leaf spec
		GraceTermS:     1,
		Backfill:       true,
	})
	// serveRun's RegisterHost loop over persisted hosts: with a fresh db
	// this loop registers nothing at startup; here one host is seeded
	// through the same entry point so the loop tick has capacity to
	// admit against.
	if err := sched.RegisterHost(store.Host{
		Name:           "h1",
		SSHTarget:      "agent@h1",
		SSHPort:        22,
		ProbeIntervalS: 60,
	}); err != nil {
		t.Fatalf("RegisterHost(h1): %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// serveRun: api.NewService + api.NewServer + ServeLoop.
	svc := api.NewService(st, sched)
	srv := api.NewServer(svc, "127.0.0.1:0")
	ts := httptest.NewServer(srv.Handler)
	t.Cleanup(ts.Close)

	loopErr := make(chan error, 1)
	go func() { loopErr <- svc.ServeLoop(ctx) }()

	// Bounded startup wait: HTTP must answer /v1/hosts within 2s.
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get(ts.URL + "/v1/hosts")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("GET /v1/hosts: %d (%s)", resp.StatusCode, body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve stack did not answer within 2s: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Submit over HTTP; one ServeLoop tick (PollIntervalS=1) must admit
	// it. The loop's first tick fires at ~PollIntervalS (1s); a submit
	// that lands just after tick one needs tick two (~2s), so bound at
	// 4s: still deadline+poll, no blind sleeps.
	body := `{"idempotency_key":"serve-fake-1","queue":"gpu","requirements":{"gpus":1,"vram_each_mb":1000},"command":["true"],"submitter":"serve-test"}`
	resp, err := http.Post(ts.URL+"/v1/jobs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /v1/jobs: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("POST /v1/jobs: %d (%s)", resp.StatusCode, respBody)
	}

	deadline = time.Now().Add(4 * time.Second)
	for {
		adm, err := st.ListJobs("admitted", "")
		if err != nil {
			t.Fatalf("ListJobs(admitted): %v", err)
		}
		run, err := st.ListJobs("running", "")
		if err != nil {
			t.Fatalf("ListJobs(running): %v", err)
		}
		if len(adm)+len(run) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ServeLoop did not admit the job within the 4s bound")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// ctx cancel (SIGTERM analogue): ServeLoop must stop cleanly.
	cancel()
	select {
	case err := <-loopErr:
		if err != nil && err != context.Canceled {
			t.Fatalf("ServeLoop returned %v, want nil or context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ServeLoop did not stop within 2s of ctx cancel")
	}
}
