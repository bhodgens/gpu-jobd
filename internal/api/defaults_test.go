package api_test

// defaults_test.go covers brief R (2026-12-14, new file): the api-layer
// submit defaults. cleanup_orphans is a *bool on SubmitRequest (nil ->
// true, explicit values honored), and notify resolution follows
// explicit URL > 'none' sentinel (case-insensitive opt-out) > the
// JOBD_NOTIFY_URL fleet default captured in NewService.

import (
	"encoding/json"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/store"
)

// newDefaultsService builds a bare Service over an :memory: store —
// SubmitJob only needs the store. Fresh construction per case so
// t.Setenv("JOBD_NOTIFY_URL", ...) is captured deterministically.
func newDefaultsService(t *testing.T) *api.Service {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return api.NewService(st, nil)
}

func submitReq(key string) api.SubmitRequest {
	return api.SubmitRequest{
		IdempotencyKey: key,
		Queue:          "gpu",
		Requirements:   store.Requirements{GPUs: 1, VRAMEachMB: 1000},
		Command:        []string{"true"},
		Submitter:      "defaults-test",
	}
}

// ---------------------------------------------------------------- cleanup_orphans

func TestSubmitCleanupOrphansPointerDefault(t *testing.T) {
	tr := func(t *testing.T, name string, set func(*api.SubmitRequest), want bool) {
		t.Helper()
		svc := newDefaultsService(t)
		req := submitReq(name)
		if set != nil {
			set(&req)
		}
		view, dup, err := svc.SubmitJob(req)
		if err != nil || dup {
			t.Fatalf("SubmitJob(%s) = (dup %v, err %v), want fresh submit", name, dup, err)
		}
		if view.CleanupOrphans != want {
			t.Fatalf("%s: CleanupOrphans = %v, want %v", name, view.CleanupOrphans, want)
		}
	}
	tr(t, "ptr-nil", nil, true)
	tr(t, "ptr-true", func(r *api.SubmitRequest) { v := true; r.CleanupOrphans = &v }, true)
	tr(t, "ptr-false", func(r *api.SubmitRequest) { v := false; r.CleanupOrphans = &v }, false)
}

// ---------------------------------------------------------------- notify default

func TestSubmitNotifyFleetDefault(t *testing.T) {
	t.Setenv("JOBD_NOTIFY_URL", "http://127.0.0.1:9/fleet-hook")
	svc := newDefaultsService(t)

	// No request notify_url -> the fleet default is persisted pending.
	view, _, err := svc.SubmitJob(submitReq("notify-env-default"))
	if err != nil {
		t.Fatalf("SubmitJob(env default) error = %v", err)
	}
	if view.NotifyURL != "http://127.0.0.1:9/fleet-hook" {
		t.Fatalf("NotifyURL = %q, want the JOBD_NOTIFY_URL value", view.NotifyURL)
	}
	if view.NotifyState != "pending" {
		t.Fatalf("NotifyState = %q, want pending", view.NotifyState)
	}

	// Explicit URL wins over the env default.
	req := submitReq("notify-explicit")
	req.NotifyURL = "https://example.test/hook"
	view, _, err = svc.SubmitJob(req)
	if err != nil {
		t.Fatalf("SubmitJob(explicit) error = %v", err)
	}
	if view.NotifyURL != "https://example.test/hook" {
		t.Fatalf("NotifyURL = %q, want the explicit URL to win", view.NotifyURL)
	}

	// 'none' (any case) opts out of the fleet default: empty URL, none.
	for _, sentinel := range []string{"none", "None", "NONE"} {
		req := submitReq("notify-optout-" + sentinel)
		req.NotifyURL = sentinel
		view, _, err = svc.SubmitJob(req)
		if err != nil {
			t.Fatalf("SubmitJob(%s) error = %v", sentinel, err)
		}
		if view.NotifyURL != "" || view.NotifyState != "none" {
			t.Fatalf("sentinel %q: (url %q, state %q), want (\"\", none)",
				sentinel, view.NotifyURL, view.NotifyState)
		}
	}
}

func TestSubmitNotifyNoEnvStaysOptIn(t *testing.T) {
	t.Setenv("JOBD_NOTIFY_URL", "")
	svc := newDefaultsService(t)
	view, _, err := svc.SubmitJob(submitReq("notify-no-env"))
	if err != nil {
		t.Fatalf("SubmitJob error = %v", err)
	}
	if view.NotifyURL != "" || view.NotifyState != "none" {
		t.Fatalf("without env default: (url %q, state %q), want (\"\", none)",
			view.NotifyURL, view.NotifyState)
	}
}

// ---------------------------------------------------------------- foreign policy

func TestSubmitForeignPolicyFitDefault(t *testing.T) {
	svc := newDefaultsService(t)
	view, _, err := svc.SubmitJob(submitReq("policy-default-fit"))
	if err != nil {
		t.Fatalf("SubmitJob error = %v", err)
	}
	if view.ForeignPolicy != "fit" {
		t.Fatalf("default ForeignPolicy = %q, want fit", view.ForeignPolicy)
	}
	req := submitReq("policy-explicit-block")
	req.ForeignPolicy = "block"
	view, _, err = svc.SubmitJob(req)
	if err != nil {
		t.Fatalf("SubmitJob(block) error = %v", err)
	}
	if view.ForeignPolicy != "block" {
		t.Fatalf("explicit ForeignPolicy = %q, want block", view.ForeignPolicy)
	}

	// The HTTP JobView JSON surfaces the same default.
	b, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal view: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	if raw["foreign_policy"] != "block" || raw["cleanup_orphans"] != true {
		t.Fatalf("JobView JSON = (policy %v, cleanup %v), want (block, true)",
			raw["foreign_policy"], raw["cleanup_orphans"])
	}
}
