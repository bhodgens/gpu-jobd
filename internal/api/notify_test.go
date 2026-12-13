package api_test

// notify_test.go (brief H, problem 2, api half): terminal-state webhook
// delivery. An httptest receiver captures the POST; the job lifecycle is
// driven through the real fixture (store + scheduler + Fake transport) and
// the notify tick (Notifier.NotifyOnce) is run directly. Also pins
// submit-time validation (bad notify_url -> 400) and the JobView notify
// fields.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"gpu-jobd/internal/api"
)

// receiver is an httptest webhook endpoint that records the POSTs it
// answers, with a fixed response status.
type receiver struct {
	ts   *httptest.Server
	mu   sync.Mutex
	seen []webhookPayload
	raw  []map[string]any // raw decoded bodies (key-presence checks)
	last string           // last Content-Type header seen
}

// webhookPayload mirrors the pinned notify POST body.
type webhookPayload struct {
	JobID     float64 `json:"job_id"`
	State     string  `json:"state"`
	ExitCode  *int    `json:"exit_code"`
	Queue     string  `json:"queue"`
	Submitter string  `json:"submitter"`
	EndedAt   *int64  `json:"ended_at"`
	Signature string  `json:"signature"`
}

func newReceiver(t *testing.T, status int) *receiver {
	t.Helper()
	r := &receiver{}
	r.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(req.Body)
		var p webhookPayload
		_ = json.Unmarshal(body, &p)
		var raw map[string]any
		_ = json.Unmarshal(body, &raw)
		r.mu.Lock()
		r.seen = append(r.seen, p)
		r.raw = append(r.raw, raw)
		r.last = req.Header.Get("Content-Type")
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
	}))
	t.Cleanup(r.ts.Close)
	return r
}

func (r *receiver) url() string { return r.ts.URL + "/hook" }

func (r *receiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

func (r *receiver) payload(i int) webhookPayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seen[i]
}

func (r *receiver) contentType() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// missingKeys reports which of keys are absent from the i-th raw payload.
func (r *receiver) missingKeys(i int, keys ...string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	m := r.raw[i]
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			out = append(out, k)
		}
	}
	return out
}

// submitWithNotify POSTs a job carrying notify_url and returns its id.
func submitWithNotify(t *testing.T, tsURL string, key, notifyURL string) int64 {
	t.Helper()
	body := submitBody(key)
	body["notify_url"] = notifyURL
	code, m := postJSON(t, tsURL+"/v1/jobs", body)
	wantCode(t, "POST /v1/jobs ("+key+")", code, http.StatusOK)
	return idOf(t, m, key)
}

// ---------------------------------------------------------------- happy path

// TestNotifySendsOnTerminal: submit with notify_url -> pending in the
// JobView; a pre-terminal tick sends nothing; after done, one tick POSTs
// the pinned payload and the row flips to 'sent'; a second tick is a no-op.
func TestNotifySendsOnTerminal(t *testing.T) {
	recv := newReceiver(t, http.StatusOK)

	svc, ts, tp := newAPIFixture(t)
	id := submitWithNotify(t, ts.URL, "notify-send-1", recv.url())

	// JobView carries the notify fields (snake_case, docs/api.md shape).
	_, job := getJSON(t, ts.URL+"/v1/jobs/"+strconv.FormatInt(id, 10))
	if job["notify_url"] != recv.url() {
		t.Fatalf("job view notify_url = %v, want %q", job["notify_url"], recv.url())
	}
	if job["notify_state"] != "pending" {
		t.Fatalf("job view notify_state = %v, want pending", job["notify_state"])
	}

	ctx := context.Background()
	now := time.Now().Unix()
	if _, err := svc.Sched.AdmitOnce(ctx, now); err != nil {
		t.Fatalf("AdmitOnce: %v", err)
	}
	if err := svc.Sched.PollOnce(ctx, now); err != nil {
		t.Fatalf("PollOnce (launch): %v", err)
	}

	n := api.NewNotifier(svc.St)

	// Not terminal yet: a tick must NOT fire.
	if err := n.NotifyOnce(ctx); err != nil {
		t.Fatalf("NotifyOnce (pre-terminal): %v", err)
	}
	if recv.count() != 0 {
		t.Fatalf("receiver got %d POSTs pre-terminal, want 0", recv.count())
	}

	j, err := svc.St.GetJob(id)
	if err != nil || j.RemotePID == nil {
		t.Fatalf("running job after launch: (%v, %v)", j, err)
	}
	tp.Finish(*j.RemotePID, 0)
	if err := svc.Sched.PollOnce(ctx, now+2); err != nil {
		t.Fatalf("PollOnce (finish): %v", err)
	}
	row, err := svc.St.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if row.State != "done" {
		t.Fatalf("state = %q, want done", row.State)
	}

	if err := n.NotifyOnce(ctx); err != nil {
		t.Fatalf("NotifyOnce: %v", err)
	}
	if recv.count() != 1 {
		t.Fatalf("receiver POSTs = %d, want 1", recv.count())
	}
	rec := recv.payload(0)
	if int64(rec.JobID) != id {
		t.Fatalf("payload job_id = %v, want %d", rec.JobID, id)
	}
	if rec.State != "done" {
		t.Fatalf("payload state = %q, want done", rec.State)
	}
	if rec.Queue != "gpu" {
		t.Fatalf("payload queue = %q, want gpu", rec.Queue)
	}
	if rec.Submitter != "hermes-session-sa-1" {
		t.Fatalf("payload submitter = %q, want the submitter", rec.Submitter)
	}
	if rec.ExitCode == nil || *rec.ExitCode != 0 {
		t.Fatalf("payload exit_code = %v, want 0", rec.ExitCode)
	}
	if ct := recv.contentType(); ct != "application/json" {
		t.Fatalf("POST Content-Type = %q, want application/json", ct)
	}
	// The pinned payload keys must all be present (signature is the job
	// fingerprint; the fixture path never sets one, so '' is valid — the
	// KEY is the contract).
	if missing := recv.missingKeys(0, "job_id", "state", "exit_code", "queue",
		"submitter", "ended_at", "signature"); len(missing) > 0 {
		t.Fatalf("payload missing keys %v", missing)
	}

	row, _ = svc.St.GetJob(id)
	if row.NotifyState != "sent" {
		t.Fatalf("notify_state = %q, want sent", row.NotifyState)
	}

	// Idempotent: a second tick sends nothing (no longer pending).
	if err := n.NotifyOnce(ctx); err != nil {
		t.Fatalf("second NotifyOnce: %v", err)
	}
	if recv.count() != 1 {
		t.Fatalf("receiver POSTs after second tick = %d, want still 1", recv.count())
	}
}

// ---------------------------------------------------------------- failure path

// TestNotifyFailureRetriesThenGivesUp: receiver always 500 -> the tick keeps
// the job pending across attempts and marks it 'failed' at the budget (5
// attempts per process); 'failed' jobs leave the scan.
func TestNotifyFailureRetriesThenGivesUp(t *testing.T) {
	recv := newReceiver(t, http.StatusInternalServerError)

	svc, ts, tp := newAPIFixture(t)
	id := submitWithNotify(t, ts.URL, "notify-fail-1", recv.url())

	ctx := context.Background()
	now := time.Now().Unix()
	if _, err := svc.Sched.AdmitOnce(ctx, now); err != nil {
		t.Fatalf("AdmitOnce: %v", err)
	}
	if err := svc.Sched.PollOnce(ctx, now); err != nil {
		t.Fatalf("PollOnce (launch): %v", err)
	}
	j, err := svc.St.GetJob(id)
	if err != nil || j.RemotePID == nil {
		t.Fatalf("running job: (%v, %v)", j, err)
	}
	tp.Finish(*j.RemotePID, 0)
	if err := svc.Sched.PollOnce(ctx, now+2); err != nil {
		t.Fatalf("PollOnce (finish): %v", err)
	}

	n := api.NewNotifier(svc.St)
	for i := 1; i <= 5; i++ {
		if err := n.NotifyOnce(ctx); err != nil {
			t.Fatalf("NotifyOnce %d: %v", i, err)
		}
		row, err := svc.St.GetJob(id)
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if i < 5 && row.NotifyState != "pending" {
			t.Fatalf("attempt %d: notify_state = %q, want pending", i, row.NotifyState)
		}
	}
	if recv.count() != 5 {
		t.Fatalf("receiver POSTs = %d, want 5 (one per tick)", recv.count())
	}
	row, _ := svc.St.GetJob(id)
	if row.NotifyState != "failed" {
		t.Fatalf("after budget: notify_state = %q, want failed", row.NotifyState)
	}
	// 'failed' leaves the scan: no sixth attempt.
	if err := n.NotifyOnce(ctx); err != nil {
		t.Fatalf("NotifyOnce post-fail: %v", err)
	}
	if recv.count() != 5 {
		t.Fatalf("receiver POSTs after failed state = %d, want still 5", recv.count())
	}
}

// ---------------------------------------------------------------- validation

// TestSubmitRejectsBadNotifyURL: non-http(s) or unparseable notify_url ->
// 400 on POST /v1/jobs with an error body; valid schemes pass.
func TestSubmitRejectsBadNotifyURL(t *testing.T) {
	_, ts, _ := newAPIFixture(t)
	for _, bad := range []string{"ftp://hooks.example.com/x", "://missing-scheme", "/relative/path"} {
		body := submitBody("notify-bad-" + bad)
		body["notify_url"] = bad
		code, m := postJSON(t, ts.URL+"/v1/jobs", body)
		wantCode(t, "POST /v1/jobs (notify_url="+bad+")", code, http.StatusBadRequest)
		if s, ok := m["error"].(string); !ok || s == "" {
			t.Fatalf("bad notify_url %q: error body = %v, want non-empty", bad, m)
		}
	}
	for _, good := range []string{"http://a.example/h", "https://a.example/h?x=1"} {
		body := submitBody("notify-good-" + good)
		body["notify_url"] = good
		code, _ := postJSON(t, ts.URL+"/v1/jobs", body)
		wantCode(t, "POST /v1/jobs (notify_url="+good+")", code, http.StatusOK)
	}
}
