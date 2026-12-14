// Package cli_test is the 00T contract-test gate for internal/cli (gate
// row F12). Tests pin the cli.Main(args []string) int contract with
// JOBD_URL from the environment, exec-free: the CLI talks HTTP to an
// httptest broker.
//
// This file intentionally fails to compile (RED: cli.Main undefined)
// until leaf 02-cli.md lands the cli package.
package cli_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/cli"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// newCLIFixture builds the broker stack (same shape as the api fixture)
// and points the CLI at it via JOBD_URL, pinned with t.Setenv.
func newCLIFixture(t *testing.T) *httptest.Server {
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
	srv := api.NewServer(svc, "127.0.0.1:0")
	ts := httptest.NewServer(srv.Handler)
	t.Cleanup(ts.Close)
	t.Setenv("JOBD_URL", ts.URL)
	return ts
}

// runCapture invokes cli.Main with stdout redirected to a pipe, returning
// (printed output, exit code). cli.Main prints to stdout per docs/api.md
// Conventions (human tables by default, raw JSON with --json).
func runCapture(t *testing.T, args ...string) (string, int) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	code := cli.Main(args)
	os.Stdout = old
	_ = w.Close()
	b, _ := io.ReadAll(r)
	_ = r.Close()
	return string(b), code
}

// ---------------------------------------------------------------- T4 / F12

// TestCLISubmitJSON: cli.Main(["submit","--queue","gpu","--json","--","true"])
// exits 0 and prints a JSON object with an id; the created job is visible
// through the HTTP API with the same id.
func TestCLISubmitJSON(t *testing.T) {
	newCLIFixture(t)

	// (brief S edit: --gpus 1 added — a bare zero-requirements submit to
	// the gpu queue now exits 1 by design.)
	out, code := runCapture(t, "submit", "--queue", "gpu", "--gpus", "1", "--json", "--", "true")
	if code != 0 {
		t.Fatalf("submit exit = %d, want 0 (stdout: %q)", code, out)
	}
	line := strings.TrimSpace(out)
	if !strings.HasPrefix(line, "{") {
		t.Fatalf("submit --json output not JSON: %q", line)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("submit --json output not valid JSON %q: %v", line, err)
	}
	idf, ok := m["id"].(float64)
	if !ok || idf <= 0 {
		t.Fatalf("submit --json: id = %v (%T), want positive number in %v", m["id"], m["id"], m)
	}

	// The job is visible through the HTTP API with the same id.
	resp, err := http.Get(fmt.Sprintf("%s/v1/jobs/%d", os.Getenv("JOBD_URL"), int64(idf)))
	if err != nil {
		t.Fatalf("GET job after CLI submit: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET job after CLI submit: status = %d, want 200", resp.StatusCode)
	}
}

// TestCLIStatusJSON: cli.Main(["status","<id>","--json"]) exits 0 and
// prints the job JSON with snake_case fields; status of an unknown id
// exits nonzero.
func TestCLIStatusJSON(t *testing.T) {
	ts := newCLIFixture(t)

	// Create a job through the API so status has something to show.
	body := `{"idempotency_key":"cli-status-key","queue":"gpu",` +
		`"requirements":{"gpus":1,"vram_each_mb":16000},` +
		`"command":["true"],"submitter":"cli-test"}`
	resp, err := http.Post(ts.URL+"/v1/jobs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /v1/jobs: %v", err)
	}
	var created map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode submit response: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/jobs: status = %d", resp.StatusCode)
	}
	idf, ok := created["id"].(float64)
	if !ok {
		t.Fatalf("submit response missing id: %v", created)
	}
	id := int64(idf)

	out, code := runCapture(t, "status", fmt.Sprintf("%d", id), "--json")
	if code != 0 {
		t.Fatalf("status exit = %d, want 0 (stdout: %q)", code, out)
	}
	var job map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &job); err != nil {
		t.Fatalf("status --json output not valid JSON %q: %v", out, err)
	}
	for _, field := range []string{"id", "idempotency_key", "queue", "state"} {
		if _, ok := job[field]; !ok {
			t.Fatalf("status --json: missing snake_case field %q in %v", field, job)
		}
	}
	if job["idempotency_key"] != "cli-status-key" {
		t.Fatalf("status --json: idempotency_key = %v, want %q",
			job["idempotency_key"], "cli-status-key")
	}

	// Unknown id: nonzero exit.
	_, code = runCapture(t, "status", "424242")
	if code == 0 {
		t.Fatalf("status of unknown id: exit = 0, want nonzero")
	}
}

// TestCLIListJSON: cli.Main(["list","--json"]) exits 0 and prints a JSON
// array of jobs with snake_case fields.
func TestCLIListJSON(t *testing.T) {
	ts := newCLIFixture(t)

	// Seed one job through the API so list has something to show.
	body := `{"idempotency_key":"cli-list-key","queue":"gpu",` +
		`"requirements":{"gpus":1,"vram_each_mb":16000},` +
		`"command":["true"],"submitter":"cli-test"}`
	resp, err := http.Post(ts.URL+"/v1/jobs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /v1/jobs: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/jobs: status = %d", resp.StatusCode)
	}

	out, code := runCapture(t, "list", "--json")
	if code != 0 {
		t.Fatalf("list exit = %d, want 0 (stdout: %q)", code, out)
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &items); err != nil {
		t.Fatalf("list --json output not a JSON array %q: %v", out, err)
	}
	if len(items) != 1 {
		t.Fatalf("list --json: len = %d, want 1", len(items))
	}
	if _, ok := items[0]["idempotency_key"]; !ok {
		t.Fatalf("list --json: missing snake_case \"idempotency_key\": %v", items[0])
	}
}

// TestCLIUnknownVerb: an unknown verb exits nonzero.
func TestCLIUnknownVerb(t *testing.T) {
	newCLIFixture(t)

	_, code := runCapture(t, "frobnicate")
	if code == 0 {
		t.Fatalf("unknown verb: exit = 0, want nonzero")
	}
}

// TestCLINoJobdURL: with JOBD_URL unset, the CLI exits nonzero with error
// text (not a panic, not an empty failure).
func TestCLINoJobdURL(t *testing.T) {
	t.Setenv("JOBD_URL", "")

	out, code := runCapture(t, "list")
	if code == 0 {
		t.Fatalf("JOBD_URL unset: exit = 0, want nonzero")
	}
	combined := strings.TrimSpace(out)
	if combined == "" {
		t.Fatalf("JOBD_URL unset: no error text printed (stdout: %q)", out)
	}
}
