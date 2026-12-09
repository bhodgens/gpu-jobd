// Package e2e_test proves the master Integration Test Plan item 4
// scenario end to end (leaf plans/v1/06-e2e-fake-transport.md):
//
//	Open(":memory:") store + Fake transport -> register 1 host with 2
//	GPUs -> submit 3 jobs (one needs 2 GPUs) -> AdmitOnce admits FIFO,
//	third waits -> Finish first job -> PollOnce transitions done +
//	records duration sample -> Estimate of queued job uses median ->
//	gate job with not_before future stays queued -> interruptible lease
//	revoked by may_preempt job at front.
//
// TestE2EScenario drives the scheduler directly (AdmitOnce/PollOnce +
// Fake.Finish seam); TestE2EHTTP drives the identical scenario through
// the C4 HTTP layer (api.NewServer via httptest); TestServeFake
// (serve_fake_test.go) exercises the cmd/jobd serve wiring shape.
//
// Note on signatures: the v1 stack leaves store.Job.Signature to the
// submitter (normalized cmd fingerprint; SubmitRequest carries none, so
// HTTP-submitted jobs have ""), and the scheduler records/reads duration
// medians per signature. Scenario jobs that need ETA history set it
// explicitly, exactly like the scheduler gate fixtures.
package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// ---- shared rig -----------------------------------------------------

// rig is the in-memory broker stack shared by both scenario variants.
type rig struct {
	st    store.Store
	tp    *transport.Fake
	sched *scheduler.Scheduler
}

// newRig builds store.Open(":memory:") + transport.NewFake scripted with
// host "h1" (V100 32GB + RTX 3060 12GB) BEFORE RegisterHost (the
// scheduler probes once at registration) + a scheduler with the host
// registered. Same shape as the api/cli/scheduler fixtures.
func newRig(t *testing.T) *rig {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tp := transport.NewFake()
	tp.SetProbe("h1", transport.DeviceInventory{
		Devices: []transport.DeviceReport{
			{Key: "gpu0", Model: "V100", Runtime: "cuda",
				VRAMTotalMB: iptr(32768), VRAMFreeMB: iptr(32768)},
			{Key: "gpu1", Model: "RTX 3060", Runtime: "cuda",
				VRAMTotalMB: iptr(12288), VRAMFreeMB: iptr(12288)},
		},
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
		ProbeIntervalS: 60,
	}); err != nil {
		t.Fatalf("RegisterHost(h1): %v", err)
	}
	return &rig{st: st, tp: tp, sched: sched}
}

func iptr(n int64) *int64 { return &n }

// gpuCount returns the number of gpu-kind devices in the store.
func gpuCount(t *testing.T, r *rig) int {
	t.Helper()
	devs, err := r.st.ListDevices()
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	n := 0
	for _, d := range devs {
		if d.Kind == "gpu" {
			n++
		}
	}
	return n
}

func state(t *testing.T, r *rig, id int64) string {
	t.Helper()
	j, err := r.st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob(%d): %v", id, err)
	}
	return j.State
}

func wantState(t *testing.T, r *rig, id int64, want string) {
	t.Helper()
	if got := state(t, r, id); got != want {
		t.Fatalf("job %d state = %q, want %q", id, got, want)
	}
}

func admit(t *testing.T, r *rig, now int64) map[int64]bool {
	t.Helper()
	ids, err := r.sched.AdmitOnce(context.Background(), now)
	if err != nil {
		t.Fatalf("AdmitOnce(now=%d): %v", now, err)
	}
	set := make(map[int64]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func poll(t *testing.T, r *rig, now int64) {
	t.Helper()
	if err := r.sched.PollOnce(context.Background(), now); err != nil {
		t.Fatalf("PollOnce(now=%d): %v", now, err)
	}
}

// pidOf returns the running job's remote pid (its Fake handle for
// tp.Finish).
func pidOf(t *testing.T, r *rig, id int64) int {
	t.Helper()
	j, err := r.st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob(%d): %v", id, err)
	}
	if j.RemotePID == nil {
		t.Fatalf("job %d has no RemotePID (state=%s)", id, j.State)
	}
	return *j.RemotePID
}

// finishJob drives a running job to its terminal state through the Fake
// seam: Finish(pid, exit) + PollOnce.
func finishJob(t *testing.T, r *rig, id int64, exit int, now int64) {
	t.Helper()
	r.tp.Finish(pidOf(t, r, id), exit)
	poll(t, r, now)
}

// releaseAllLeases releases every held lease (fleet cleanup between
// scenario legs).
func releaseAllLeases(t *testing.T, r *rig, now int64) {
	t.Helper()
	leases, err := r.st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases: %v", err)
	}
	for _, l := range leases {
		if err := r.st.ReleaseLease(l.ID, "released", now); err != nil {
			t.Fatalf("ReleaseLease(%d): %v", l.ID, err)
		}
	}
}

// preemptStep is the interruptible-lease preemption leg shared by both
// scenario variants: with an otherwise free GPU fleet, one GPU is leased
// with tag "interruptible"; a may_preempt job at the QUEUE FRONT must
// have that lease revoked within AdmitOnce and be admitted itself, with
// a preempt_requested event left on the audit log. Any pre-existing
// held leases are released first so the interruptible lease is the only
// blocker (a non-interruptible co-blocker would legally refuse the job).
func preemptStep(t *testing.T, r *rig, key string, now int64) {
	t.Helper()
	releaseAllLeases(t, r, now)

	leaseID, err := r.st.CreateLease(store.Lease{
		Holder:     key + "-night-holder",
		DeviceIDs:  []string{"h1:gpu0"},
		Tags:       []string{"interruptible"},
		AcquiredAt: now,
		State:      "held",
	})
	if err != nil {
		t.Fatalf("CreateLease(interruptible): %v", err)
	}
	id, err := r.st.CreateJob(store.Job{
		IdempotencyKey: key + "-PREEMPT",
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 12288},
		Command:        []string{"sleep", "1"},
		Submitter:      "e2e",
		Priority:       "normal",
		MayPreemptTags: []string{"interruptible"},
		State:          "queued",
		QueuedAt:       now,
		CreatedAt:      now,
	})
	if err != nil {
		t.Fatalf("CreateJob(%s-PREEMPT): %v", key, err)
	}
	// Preemption only applies to the QUEUE FRONT (AdmitOnce walks FIFO);
	// earlier queued jobs (lease-blocked, future-gated) are moved behind
	// via the documented manual reorder path.
	if err := r.st.Reorder(id, 1, "e2e", now); err != nil {
		t.Fatalf("Reorder(%d): %v", id, err)
	}
	got := admit(t, r, now+1)
	if !got[id] {
		t.Fatalf("may_preempt front job %d not admitted by revoking interruptible lease", id)
	}
	leases, err := r.st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases: %v", err)
	}
	for _, l := range leases {
		if l.ID == leaseID {
			t.Fatalf("interruptible lease %d still active after preemption", leaseID)
		}
	}
	events, err := r.st.EventsFor("lease", leaseID)
	if err != nil {
		t.Fatalf("EventsFor(lease,%d): %v", leaseID, err)
	}
	saw := false
	for _, e := range events {
		if e.Type == "preempt_requested" {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("no preempt_requested event on lease %d", leaseID)
	}
}

// ---- T3: TestE2EScenario (direct store/scheduler/fake calls) --------

// TestE2EScenario walks every step of master Integration Test Plan #4,
// one t.Run per step.
func TestE2EScenario(t *testing.T) {
	const now = 1_700_000_000
	r := newRig(t)

	t.Run("1 host with 2 GPUs registered", func(t *testing.T) {
		if got := gpuCount(t, r); got != 2 {
			t.Fatalf("host h1 has %d gpu devices, want 2", got)
		}
	})

	var a, b, c int64
	t.Run("submit A(1 GPU) B(1 GPU) C(2 GPUs)", func(t *testing.T) {
		a, b, c = scenarioJobs(t, r, now)
		for _, id := range []int64{a, b, c} {
			wantState(t, r, id, "queued")
		}
	})

	t.Run("AdmitOnce admits A,B FIFO not C", func(t *testing.T) {
		got := admit(t, r, now)
		if !got[a] || !got[b] {
			t.Fatalf("AdmitOnce admitted %v; want A(%d) and B(%d)", got, a, b)
		}
		if got[c] {
			t.Fatalf("AdmitOnce admitted C(%d) needing 2 GPUs; must wait", c)
		}
		wantState(t, r, a, "admitted")
		wantState(t, r, b, "admitted")
		wantState(t, r, c, "queued")
	})

	t.Run("PollOnce launches A and B", func(t *testing.T) {
		poll(t, r, now)
		wantState(t, r, a, "running")
		wantState(t, r, b, "running")
	})

	t.Run("Finish A's pid; PollOnce -> A done + duration sample", func(t *testing.T) {
		finishJob(t, r, a, 0, now+60)
		wantState(t, r, a, "done")
		ja, err := r.st.GetJob(a)
		if err != nil {
			t.Fatalf("GetJob(%d): %v", a, err)
		}
		if ja.Signature == "" {
			t.Fatalf("job %d has empty signature; sample cannot be recorded", a)
		}
		med, err := r.st.DurationMedian(ja.Signature)
		if err != nil {
			t.Fatalf("DurationMedian(%q): %v", ja.Signature, err)
		}
		if med == nil {
			t.Fatalf("no duration sample recorded for signature %q", ja.Signature)
		}
		if *med != 60 {
			t.Fatalf("median for %q = %v, want 60 (ended-started)", ja.Signature, *med)
		}
	})

	t.Run("PollOnce: C still blocked (needs 2, B holds one)", func(t *testing.T) {
		got := admit(t, r, now+60)
		if got[c] {
			t.Fatalf("C(%d) admitted while B(%d) still holds a GPU", c, b)
		}
		wantState(t, r, c, "queued")
	})

	t.Run("Finish B; PollOnce -> C admits", func(t *testing.T) {
		finishJob(t, r, b, 0, now+120)
		wantState(t, r, b, "done")
		got := admit(t, r, now+120)
		if !got[c] {
			t.Fatalf("C(%d) not admitted after both 1-GPU jobs finished (got %v)", c, got)
		}
		poll(t, r, now+120)
		wantState(t, r, c, "running")
	})

	t.Run("Estimate of a queued job uses median", func(t *testing.T) {
		// D1 and D2 share A's command fingerprint (signature) and carry
		// no est_duration_s: their only ETA input is the recorded 60s
		// median from A. A held lease on both GPUs keeps them queued;
		// Estimate(D2) must price D1 (its queued blocker) at the median
		// 60, not the 3600 no-history fallback.
		sig := signatureOf(t, r, a)
		d1 := createQueued(t, r, "e2e-D1", sig, now+121)
		d2 := createQueued(t, r, "e2e-D2", sig, now+122)
		if _, err := r.st.CreateLease(store.Lease{
			Holder:     "e2e-holder",
			DeviceIDs:  []string{"h1:gpu0", "h1:gpu1"},
			AcquiredAt: now + 121,
			State:      "held",
		}); err != nil {
			t.Fatalf("CreateLease: %v", err)
		}
		got := admit(t, r, now+122) // both refused: blocked_by_lease
		if got[d1] || got[d2] {
			t.Fatalf("D1/D2 admitted through a held lease (got %v)", got)
		}
		wantState(t, r, d1, "queued")
		wantState(t, r, d2, "queued")

		est, err := r.sched.Estimate(d2)
		if err != nil {
			t.Fatalf("Estimate(%d): %v", d2, err)
		}
		var d1Rem *int64
		for _, blk := range est.Blockers {
			if blk.JobID == d1 {
				rem := blk.EstRemainingS
				d1Rem = &rem
			}
		}
		if d1Rem == nil {
			t.Fatalf("Estimate(%d) blockers %+v missing D1(%d)", d2, est.Blockers, d1)
		}
		if *d1Rem != 60 {
			t.Fatalf("Estimate(%d): D1 EstRemainingS = %d, want 60 (signature median)", d2, *d1Rem)
		}
	})

	t.Run("not_before future job stays queued", func(t *testing.T) {
		id, err := r.st.CreateJob(store.Job{
			IdempotencyKey: "e2e-FUTURE",
			Queue:          "gpu",
			Req:            store.Requirements{GPUs: 1, VRAMEachMB: 12288},
			Command:        []string{"sleep", "1"},
			Submitter:      "e2e",
			Priority:       "normal",
			NotBefore:      iptr(now + 1000),
			State:          "queued",
			QueuedAt:       now + 122,
			CreatedAt:      now + 122,
		})
		if err != nil {
			t.Fatalf("CreateJob(e2e-FUTURE): %v", err)
		}
		got := admit(t, r, now+123)
		if got[id] {
			t.Fatalf("future-gated job %d admitted before not_before", id)
		}
		wantState(t, r, id, "queued")
		reason, err := r.sched.WhyNotScheduled(id)
		if err != nil {
			t.Fatalf("WhyNotScheduled(%d): %v", id, err)
		}
		if reason != "not_before" {
			t.Fatalf("WhyNotScheduled = %q, want not_before", reason)
		}
	})

	t.Run("interruptible lease revoked by may_preempt front job", func(t *testing.T) {
		// Free the GPU fleet: C is running on both GPUs; finish it.
		// D1/D2/FUTURE stay queued behind their lease / future gate.
		finishJob(t, r, c, 0, now+130)
		preemptStep(t, r, "e2e", now+131)
	})
}

// scenarioJobs is the canonical 3-job setup: A and B each want 1 GPU
// with 12GB VRAM (both fit); C wants 2 GPUs, which cannot fit anywhere
// while A or B holds one. FIFO order A, B, C by queued_at.
func scenarioJobs(t *testing.T, r *rig, now int64) (a, b, c int64) {
	t.Helper()
	sub := func(key string, gpus int, seq int64) int64 {
		t.Helper()
		id, err := r.st.CreateJob(store.Job{
			IdempotencyKey: key,
			Queue:          "gpu",
			Req:            store.Requirements{GPUs: gpus, VRAMEachMB: 12288},
			Command:        []string{"bash", "-lc", "echo " + key},
			Signature:      "sig-" + key,
			Submitter:      "e2e",
			Priority:       "normal",
			State:          "queued",
			QueuedAt:       now + seq,
			CreatedAt:      now + seq,
		})
		if err != nil {
			t.Fatalf("CreateJob(%s): %v", key, err)
		}
		return id
	}
	a = sub("e2e-A", 1, 0)
	b = sub("e2e-B", 1, 1)
	c = sub("e2e-C", 2, 2)
	return a, b, c
}

// createQueued creates one queued job with the given signature and no
// user duration estimate.
func createQueued(t *testing.T, r *rig, key, sig string, queuedAt int64) int64 {
	t.Helper()
	id, err := r.st.CreateJob(store.Job{
		IdempotencyKey: key,
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 12288},
		Command:        []string{"bash", "-lc", "echo " + key},
		Signature:      sig,
		Submitter:      "e2e",
		Priority:       "normal",
		State:          "queued",
		QueuedAt:       queuedAt,
		CreatedAt:      queuedAt,
	})
	if err != nil {
		t.Fatalf("CreateJob(%s): %v", key, err)
	}
	return id
}

func signatureOf(t *testing.T, r *rig, id int64) string {
	t.Helper()
	j, err := r.st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob(%d): %v", id, err)
	}
	return j.Signature
}

// ---- T4: TestE2EHTTP (same scenario over the C4 HTTP layer) ---------

// TestE2EHTTP drives the identical scenario through api.NewServer
// endpoints with httptest: submissions, state reads, Estimate, the why
// endpoint, lease acquisition, and preemption all via /v1 HTTP.
func TestE2EHTTP(t *testing.T) {
	const now = 1_700_000_000
	r := newRig(t)
	svc := api.NewService(r.st, r.sched)
	ts := httptest.NewServer(api.NewServer(svc, "127.0.0.1:0").Handler)
	t.Cleanup(ts.Close)

	get := func(path string) (int, map[string]any, []byte) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		return resp.StatusCode, m, body
	}
	getList := func(path string) (int, []map[string]any) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var items []map[string]any
		_ = json.Unmarshal(body, &items)
		return resp.StatusCode, items
	}
	post := func(path string, body any) (int, map[string]any) {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		resp, err := http.Post(ts.URL+path, "application/json", strings.NewReader(string(b)))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		rb, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var m map[string]any
		_ = json.Unmarshal(rb, &m)
		return resp.StatusCode, m
	}
	stateOf := func(id int64) string {
		code, m, body := get(fmt.Sprintf("/v1/jobs/%d", id))
		if code != 200 {
			t.Fatalf("GET job %d: %d (%s)", id, code, body)
		}
		return m["state"].(string)
	}

	// Step 1: 1 host 2 GPUs over GET /v1/devices.
	code, devList := getList("/v1/devices")
	if code != 200 {
		t.Fatalf("GET /v1/devices: %d", code)
	}
	gpus := 0
	for _, d := range devList {
		if d["kind"] == "gpu" {
			gpus++
		}
	}
	if gpus != 2 {
		t.Fatalf("/v1/devices shows %d gpus, want 2", gpus)
	}

	// Step 2: submit A, B, C over POST /v1/jobs.
	submit := func(key string, gpus int, extra map[string]any) int64 {
		t.Helper()
		body := map[string]any{
			"idempotency_key": key,
			"queue":           "gpu",
			"requirements":    map[string]any{"gpus": gpus, "vram_each_mb": 12288},
			"command":         []string{"bash", "-lc", "echo " + key},
			"submitter":       "e2e-http",
		}
		for k, v := range extra {
			body[k] = v
		}
		code, m := post("/v1/jobs", body)
		if code != 200 {
			t.Fatalf("POST /v1/jobs(%s): %d %v", key, code, m)
		}
		if dup, _ := m["duplicate"].(bool); dup {
			t.Fatalf("submit %s reported duplicate", key)
		}
		return int64(m["id"].(float64))
	}
	a := submit("http-A", 1, nil)
	b := submit("http-B", 1, nil)
	c := submit("http-C", 2, nil)

	// Step 3: AdmitOnce admits A,B FIFO not C (the serve loop tick).
	got := admit(t, r, now)
	if !got[a] || !got[b] || got[c] {
		t.Fatalf("HTTP scenario: admitted %v; want A,B not C", got)
	}
	poll(t, r, now)
	if stateOf(a) != "running" || stateOf(b) != "running" {
		t.Fatalf("after PollOnce A=%s B=%s, want running/running", stateOf(a), stateOf(b))
	}

	// Step 4: Finish A -> done; C still blocked by B's GPU.
	r.tp.Finish(pidOf(t, r, a), 0)
	poll(t, r, now+60)
	if stateOf(a) != "done" {
		t.Fatalf("A=%s after Finish+PollOnce, want done", stateOf(a))
	}
	if got := admit(t, r, now+60); got[c] {
		t.Fatalf("C admitted while B holds a GPU")
	}

	// Step 5: Finish B -> C admits and runs.
	r.tp.Finish(pidOf(t, r, b), 0)
	poll(t, r, now+120)
	if got := admit(t, r, now+120); !got[c] {
		t.Fatalf("C not admitted after A,B done (got %v)", got)
	}
	poll(t, r, now+120)
	if stateOf(c) != "running" {
		t.Fatalf("C=%s, want running", stateOf(c))
	}

	// Step 6: Estimate endpoint uses the signature median. Seed the
	// history for the shared fingerprint (A over HTTP carries "" and is
	// skipped by design), queue two twin jobs, hold both GPUs with a
	// lease, then GET /v1/jobs/<d2>/estimate: D1's est_remaining_s must
	// be the median 60, not the 3600 fallback.
	if err := r.st.AddDurationSample("sig-http-A", 60, 0, now+60); err != nil {
		t.Fatalf("AddDurationSample: %v", err)
	}
	d1 := createQueued(t, r, "http-D1", "sig-http-A", now+121)
	d2 := createQueued(t, r, "http-D2", "sig-http-A", now+122)
	if _, err := r.st.CreateLease(store.Lease{
		Holder:     "holder-http",
		DeviceIDs:  []string{"h1:gpu0", "h1:gpu1"},
		AcquiredAt: now + 121,
		State:      "held",
	}); err != nil {
		t.Fatalf("CreateLease: %v", err)
	}
	code, em, body := get(fmt.Sprintf("/v1/jobs/%d/estimate", d2))
	if code != 200 {
		t.Fatalf("GET estimate: %d (%s)", code, body)
	}
	if em["position"] == nil || em["projected_start"] == nil {
		t.Fatalf("estimate response missing position/projected_start: %v", em)
	}
	wantState(t, r, d2, "queued")
	d1RemOK := false
	if blocks, ok := em["blockers"].([]any); ok {
		for _, b := range blocks {
			bm, _ := b.(map[string]any)
			if int64(bm["job"].(float64)) == d1 && int64(bm["est_remaining_s"].(float64)) == 60 {
				d1RemOK = true
			}
		}
	}
	if !d1RemOK {
		t.Fatalf("estimate blockers %v missing D1 at median 60", em["blockers"])
	}
	_ = d1

	// Step 7: not_before future job stays queued; /why says not_before.
	fid := submit("http-FUTURE", 1, map[string]any{"not_before": now + 100000})
	_ = admit(t, r, now+122)
	if stateOf(fid) != "queued" {
		t.Fatalf("future job state = %s, want queued", stateOf(fid))
	}
	code, wm := mustGet(t, get, fmt.Sprintf("/v1/jobs/%d/why", fid))
	if code != 200 || wm["reason"] != "not_before" {
		t.Fatalf("why: %d %v, want reason not_before", code, wm)
	}

	// Step 8: interruptible lease (POST /v1/leases) revoked by a
	// may_preempt front job. Free the fleet first.
	r.tp.Finish(pidOf(t, r, c), 0)
	poll(t, r, now+130)
	releaseAllLeases(t, r, now+131)
	lcode, lm := post("/v1/leases", map[string]any{
		"holder":     "night-http",
		"device_ids": []string{"h1:gpu0"},
		"tags":       []string{"interruptible"},
	})
	if lcode != 200 {
		t.Fatalf("POST /v1/leases: %d %v", lcode, lm)
	}
	leaseID := int64(lm["id"].(float64))
	pid := submit("http-PREEMPT", 1, map[string]any{"may_preempt_tags": []string{"interruptible"}})
	if err := r.st.Reorder(pid, 1, "e2e-http", now+132); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	got = admit(t, r, now+132)
	if !got[pid] {
		t.Fatalf("may_preempt front job %d not admitted (got %v)", pid, got)
	}
	leases, err := r.st.ActiveLeases()
	if err != nil {
		t.Fatalf("ActiveLeases: %v", err)
	}
	for _, l := range leases {
		if l.ID == leaseID {
			t.Fatalf("interruptible lease %d still active after preemption", leaseID)
		}
	}
	// Audit trail readable over HTTP.
	code, evBody := getList(fmt.Sprintf("/v1/events?entity_type=lease&entity_id=%d", leaseID))
	if code != 200 {
		t.Fatalf("GET events: %d", code)
	}
	saw := false
	for _, e := range evBody {
		if e["Type"] == "preempt_requested" {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("no preempt_requested event over /v1/events for lease %d", leaseID)
	}
}

func mustGet(t *testing.T, get func(string) (int, map[string]any, []byte), path string) (int, map[string]any) {
	t.Helper()
	code, m, body := get(path)
	if code != 200 {
		t.Fatalf("GET %s: %d (%s)", path, code, body)
	}
	return code, m
}
