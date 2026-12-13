package api

// notify.go implements the terminal-state webhook back-channel (brief H).
//
// Jobs submitted with notify_url carry notify_state='pending' (CreateJob).
// Once a job reaches a terminal state (done|failed|canceled|preempted|
// timed_out), the notify worker POSTs a JSON summary to the URL: 2xx ->
// 'sent', anything else -> 'failed' plus a stderr log. ServeLoop starts the
// loop; it ticks every notifyTick.
//
// The attempt budget (notifyMaxAttempts) rides in an in-memory map keyed by
// job id — a pending-but-un-sendable job is retried at most that many times
// per broker process, then marked 'failed' so it stops being scanned. The
// counter does not survive a restart: after a restart a still-pending job
// gets a fresh budget, which is the intended v1 semantics (documented here
// because the column set has no attempts counter).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"gpu-jobd/internal/store"
)

const (
	// notifyTick is how often the worker scans for pending deliveries.
	notifyTick = 5 * time.Second
	// notifyMaxAttempts bounds POST tries per job per process before the
	// job is marked 'failed'.
	notifyMaxAttempts = 5
	// notifyHTTPTimeout bounds one POST (connect + body).
	notifyHTTPTimeout = 10 * time.Second
)

// terminalJobStates are the states whose arrival triggers a notification.
var terminalJobStates = map[string]bool{
	"done":      true,
	"failed":    true,
	"canceled":  true,
	"preempted": true,
	"timed_out": true,
}

// validateNotifyURL rejects non-empty URLs that are not absolute http(s).
// An empty URL (no webhook) is valid. The error text carries "notify_url"
// so the HTTP layer/humans can spot the offending field.
func validateNotifyURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("api: invalid notify_url %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("api: invalid notify_url scheme %q (want http or https)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("api: invalid notify_url %q (missing host)", raw)
	}
	return nil
}

// notifyPayload is the webhook POST body (snake_case per docs/api.md).
type notifyPayload struct {
	JobID     int64  `json:"job_id"`
	State     string `json:"state"`
	ExitCode  *int   `json:"exit_code"`
	Queue     string `json:"queue"`
	Submitter string `json:"submitter"`
	EndedAt   *int64 `json:"ended_at"`
	Signature string `json:"signature"`
}

// Notifier pushes terminal-state job webhooks. It is safe for concurrent
// use; the attempt map is its only mutable state.
type Notifier struct {
	St     store.Store
	Client *http.Client // nil -> a client with notifyHTTPTimeout

	mu       sync.Mutex
	attempts map[int64]int
}

// NewNotifier returns a Notifier over st.
func NewNotifier(st store.Store) *Notifier {
	return &Notifier{
		St:       st,
		Client:   &http.Client{Timeout: notifyHTTPTimeout},
		attempts: make(map[int64]int),
	}
}

func (n *Notifier) httpClient() *http.Client {
	if n.Client != nil {
		return n.Client
	}
	return &http.Client{Timeout: notifyHTTPTimeout}
}

// NotifyOnce scans for terminal jobs with a pending webhook and delivers
// one pass over them (one POST attempt each). Exported so ServeLoop,
// tests, and embedders can drive a tick deterministically.
func (n *Notifier) NotifyOnce(ctx context.Context) error {
	jobs, err := n.St.ListJobs("", "")
	if err != nil {
		return fmt.Errorf("api: notify: ListJobs: %w", err)
	}
	for _, j := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if j.NotifyURL == "" || j.NotifyState != "pending" || !terminalJobStates[j.State] {
			continue
		}
		n.deliver(j)
	}
	return nil
}

// deliver posts one job's terminal summary and stamps the result.
func (n *Notifier) deliver(j store.Job) {
	n.mu.Lock()
	attempt := n.attempts[j.ID] + 1
	n.attempts[j.ID] = attempt
	giveUp := attempt >= notifyMaxAttempts
	n.mu.Unlock()

	payload, err := json.Marshal(notifyPayload{
		JobID:     j.ID,
		State:     j.State,
		ExitCode:  j.ExitCode,
		Queue:     j.Queue,
		Submitter: j.Submitter,
		EndedAt:   j.EndedAt,
		Signature: j.Signature,
	})
	if err != nil {
		// Unmarshallable payload is permanent: fail without an HTTP call.
		_ = n.St.SetNotifyState(j.ID, "failed")
		fmt.Fprintf(os.Stderr, "api: notify job %d: encode payload: %v\n", j.ID, err)
		return
	}

	req, err := http.NewRequest(http.MethodPost, j.NotifyURL, bytes.NewReader(payload))
	if err != nil {
		_ = n.St.SetNotifyState(j.ID, "failed")
		fmt.Fprintf(os.Stderr, "api: notify job %d: bad notify_url %q: %v\n", j.ID, j.NotifyURL, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.httpClient().Do(req)
	if err != nil {
		if giveUp {
			_ = n.St.SetNotifyState(j.ID, "failed")
		}
		fmt.Fprintf(os.Stderr, "api: notify job %d: POST %s: %v\n", j.ID, j.NotifyURL, err)
		return
	}
	// Drain and close so the connection can be reused.
	status := resp.StatusCode
	_ = resp.Body.Close()
	if status >= 200 && status <= 299 {
		if err := n.St.SetNotifyState(j.ID, "sent"); err != nil {
			fmt.Fprintf(os.Stderr, "api: notify job %d: mark sent: %v\n", j.ID, err)
		}
		n.mu.Lock()
		delete(n.attempts, j.ID)
		n.mu.Unlock()
		return
	}
	if giveUp {
		_ = n.St.SetNotifyState(j.ID, "failed")
	}
	fmt.Fprintf(os.Stderr, "api: notify job %d: POST %s: status %d\n", j.ID, j.NotifyURL, status)
}

// defaultNotifier lazily builds the per-Service notifier (ServeLoop path).
func (s *Service) notifier() *Notifier {
	s.notifierOnce.Do(func() {
		s.notifierRef = NewNotifier(s.St)
	})
	return s.notifierRef
}

// notifyLoop runs NotifyOnce every notifyTick until ctx is canceled.
// Delivery errors are logged by the worker; the loop never exits on them.
func (s *Service) notifyLoop(ctx context.Context) {
	n := s.notifier()
	t := time.NewTicker(notifyTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := n.NotifyOnce(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "api: notify: %v\n", err)
			}
		}
	}
}
