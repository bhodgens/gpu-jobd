// Package api implements contract C4: the Service facade (C4.1) shared by
// the HTTP server, the CLI, and MCP, plus the HTTP routes of docs/api.md
// (leaf plans/v1/04-api/01-http-server.md).
//
// service.go holds the facade: every business operation delegates to the
// C1 store and the C3 scheduler; handlers in server.go hold no logic.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gpu-jobd/internal/lint"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
)

// eventView renders one store event with snake_case keys (docs/api.md).
type eventView struct {
	ID         int64          `json:"id"`
	Ts         int64          `json:"ts"`
	Actor      string         `json:"actor"`
	Type       string         `json:"type"`
	EntityType string         `json:"entity_type"`
	EntityID   int64          `json:"entity_id"`
	Detail     map[string]any `json:"detail,omitempty"`
}

// toEventViews maps store events for JSON output.
func toEventViews(events []store.Event) []eventView {
	out := make([]eventView, 0, len(events))
	for _, e := range events {
		out = append(out, eventView{
			ID: e.ID, Ts: e.Ts, Actor: e.Actor, Type: e.Type,
			EntityType: e.EntityType, EntityID: e.EntityID, Detail: e.Detail,
		})
	}
	return out
}

// Service is the single façade over the store and scheduler that the HTTP
// server, the CLI, and MCP reuse. It holds no transport of its own: remote
// operations (signal, log read-back) go through scheduler helpers.
type Service struct {
	St    store.Store
	Sched *scheduler.Scheduler

	// defaultNotifyURL is the fleet-wide notify default read once from
	// JOBD_NOTIFY_URL in NewService ("" = unset). A submit whose request
	// carries no notify_url gets this value; the request-level sentinel
	// 'none' opts a job out of it (brief R).
	defaultNotifyURL string

	// notifierRef/notifierOnce hold the lazily-built webhook worker
	// (notify.go) ServeLoop drives; zero value is valid.
	notifierOnce sync.Once
	notifierRef  *Notifier
}

// NewService returns a Service over st and sched. The fleet notify default
// is captured here from JOBD_NOTIFY_URL (read once at construction).
func NewService(st store.Store, sched *scheduler.Scheduler) *Service {
	return &Service{St: st, Sched: sched, defaultNotifyURL: os.Getenv("JOBD_NOTIFY_URL")}
}

// SubmitRequest is the POST /v1/jobs body (docs/api.md, snake_case).
// foreign_policy ('block'|'fit'|'ignore', migration 007) supersedes the
// legacy requirements.allow_foreign boolean, which stays accepted for API
// compat: allow_foreign=true maps to 'ignore' when foreign_policy is
// absent; an explicit foreign_policy wins when both are provided. An
// UNSET policy defaults to 'fit' (default changed 2026-12-14 per owner
// directive; explicit 'block' remains fully honored as the disable).
// fit_margin_mb (policy=fit safety margin, default 2048) may be set
// top-level or inside requirements (top-level wins).
// cleanup_orphans is a *bool (brief R): absent (nil) -> TRUE; explicit
// false disables the post-exit process-group sweep.
// notify_url precedence (brief R): explicit URL > 'none' sentinel
// (case-insensitive explicit opt-out) > the broker's JOBD_NOTIFY_URL
// fleet default captured in NewService.
type SubmitRequest struct {
	IdempotencyKey string             `json:"idempotency_key"`
	Queue          string             `json:"queue"`
	Requirements   store.Requirements `json:"requirements"`
	HostPin        string             `json:"host_pin,omitempty"`
	Command        []string           `json:"command"`
	EstDurationS   *int64             `json:"est_duration_s,omitempty"`
	DeadlineS      *int64             `json:"deadline_s,omitempty"`
	StallAfterS    *int64             `json:"stall_after_s,omitempty"`
	NotBefore      *int64             `json:"not_before,omitempty"`
	DependsOn      *int64             `json:"depends_on,omitempty"`
	MayPreemptTags []string           `json:"may_preempt_tags,omitempty"`
	Priority       string             `json:"priority,omitempty"`
	Submitter      string             `json:"submitter"`
	NotifyURL      string             `json:"notify_url,omitempty"`     // webhook POSTed on terminal state (migration 005); 'none' opts out of the fleet default
	CleanupOrphans *bool              `json:"cleanup_orphans"`          // TERM/KILL the job's process group after exit (migration 006); nil -> true
	ForeignPolicy  string             `json:"foreign_policy,omitempty"` // block|fit|ignore (migration 007); empty -> fit default
	FitMarginMB    *int64             `json:"fit_margin_mb,omitempty"`  // policy=fit margin MB; nil -> default 2048
	// CPUOnly (brief S) is a validation-only bypass: it permits an
	// all-zero requirements submit on a non-cpu queue. It is NOT
	// persisted and NOT part of the wire Job shape.
	CPUOnly bool `json:"cpu_only,omitempty"`
	// LintOverride (brief L) is a validation-only bypass: it accepts a
	// submit despite a CRITICAL model-size lint finding. Like CPUOnly it
	// is NOT persisted and NOT part of the wire Job shape.
	LintOverride bool `json:"lint_override,omitempty"`
	// NormalizedFlat (brief S) is set by the HTTP decoder when flat
	// top-level requirement keys were lifted into requirements; SubmitJob
	// then records a store_decision {action:'normalized',
	// reason:'flat_requirements'} event on the fresh job. Ignored on the
	// Service-level API by direct callers who state requirements properly.
	NormalizedFlat bool `json:"-"`
}

// IsCPUQueue reports whether queue names the cpu queue — the zero-req
// exemption of brief S. The default queue ("" -> "gpu") is never cpu.
func isCPUQueue(queue string) bool {
	return queue == "cpu"
}

// JobView is a job record plus its event log. The embedded Job carries
// snake_case JSON keys (docs/api.md conventions).
type JobView struct {
	store.Job
	Events []store.Event `json:"events,omitempty"`
}

// MarshalJSON renders the JobView with snake_case keys: the Job's columns
// flattened alongside the events array.
func (v JobView) MarshalJSON() ([]byte, error) {
	m := map[string]any{
		"id":               v.ID,
		"idempotency_key":  v.IdempotencyKey,
		"queue":            v.Queue,
		"requirements":     v.Req,
		"command":          v.Command,
		"is_shell":         v.IsShell,
		"submitter":        v.Submitter,
		"priority":         v.Priority,
		"signature":        v.Signature,
		"state":            v.State,
		"device_ids":       v.DeviceIDs,
		"log_path":         v.LogPath,
		"queued_at":        v.QueuedAt,
		"created_at":       v.CreatedAt,
		"requirements_raw": nil, // omitted below when unused
	}
	delete(m, "requirements_raw")
	type reqShape struct {
		GPUs         int      `json:"gpus"`
		VRAMEachMB   int64    `json:"vram_each_mb"`
		MemMB        int64    `json:"mem_mb"`
		CPUs         int      `json:"cpus"`
		Tags         []string `json:"tags"`
		HostPin      string   `json:"host_pin"`
		Runtime      string   `json:"runtime"`
		Model        string   `json:"model"`
		Arch         string   `json:"arch"`
		AllowForeign bool     `json:"allow_foreign"`
	}
	m["requirements"] = reqShape{
		GPUs:         v.Req.GPUs,
		VRAMEachMB:   v.Req.VRAMEachMB,
		MemMB:        v.Req.MemMB,
		CPUs:         v.Req.CPUs,
		Tags:         v.Req.Tags,
		HostPin:      v.Req.HostPin,
		Runtime:      v.Req.Runtime,
		Model:        v.Req.Model,
		Arch:         v.Req.Arch,
		AllowForeign: v.Req.AllowForeign,
	}
	setInt := func(key string, p *int64) {
		if p != nil {
			m[key] = *p
		} else {
			m[key] = nil
		}
	}
	setInt("est_duration_s", v.EstDurationS)
	setInt("not_before", v.NotBefore)
	setInt("depends_on", v.DependsOn)
	setInt("deadline_s", v.DeadlineS)
	setInt("stall_after_s", v.StallAfterS)
	setInt("last_beat_at", v.LastBeatAt)
	setInt("started_at", v.StartedAt)
	setInt("ended_at", v.EndedAt)
	if v.HostID != nil {
		m["host_id"] = *v.HostID
	} else {
		m["host_id"] = nil
	}
	if v.RemotePID != nil {
		m["remote_pid"] = *v.RemotePID
	} else {
		m["remote_pid"] = nil
	}
	if v.ExitCode != nil {
		m["exit_code"] = *v.ExitCode
	} else {
		m["exit_code"] = nil
	}
	m["notify_url"] = v.NotifyURL
	m["notify_state"] = v.NotifyState
	m["cleanup_orphans"] = v.CleanupOrphans
	m["foreign_policy"] = v.ForeignPolicy
	m["fit_margin_mb"] = v.FitMarginMB
	m["may_preempt_tags"] = v.MayPreemptTags
	if len(v.MayPreemptTags) == 0 {
		m["may_preempt_tags"] = []string{}
	}
	if len(v.DeviceIDs) == 0 {
		m["device_ids"] = []string{}
	}
	if v.Events != nil {
		m["events"] = toEventViews(v.Events)
	}
	return json.Marshal(m)
}

// ---------------------------------------------------------------- jobs

// SubmitJob validates req, creates the job (idempotency via the store),
// and returns its view. The bool is true when the idempotency_key already
// existed (the original job is returned untouched).
func (s *Service) SubmitJob(req SubmitRequest) (JobView, bool, error) {
	if len(req.Command) == 0 {
		return JobView{}, false, fmt.Errorf("command must be non-empty")
	}
	// Notify resolution (brief R): precedence explicit URL > 'none'
	// sentinel (case-insensitive opt-out) > the JOBD_NOTIFY_URL fleet
	// default captured in NewService. Validation runs on the RESOLVED
	// value so a bad env default surfaces at submit time.
	notifyURL := req.NotifyURL
	if strings.EqualFold(notifyURL, "none") {
		notifyURL = ""
	} else if notifyURL == "" && !strings.EqualFold(s.defaultNotifyURL, "none") {
		notifyURL = s.defaultNotifyURL
	}
	if err := validateNotifyURL(notifyURL); err != nil {
		return JobView{}, false, err
	}
	// Foreign occupancy policy (migration 007): validate the enum before
	// anything is written (bad value -> error, 400 at the HTTP layer). An
	// explicit policy wins over the legacy allow_foreign bool; when absent,
	// store.CreateJob applies the legacy mapping (allow_foreign -> ignore,
	// else the 'fit' default, changed 2026-12-14).
	switch req.ForeignPolicy {
	case "", "block", "fit", "ignore":
	default:
		return JobView{}, false, fmt.Errorf("foreign_policy must be one of block|fit|ignore, got %q", req.ForeignPolicy)
	}
	if req.FitMarginMB != nil && *req.FitMarginMB < 0 {
		return JobView{}, false, fmt.Errorf("fit_margin_mb must be >= 0")
	}
	// requirements.runtime (brief M): GPU runtime placement constraint.
	// '' = any host runtime; otherwise exact-match against the device's
	// probe runtime. Validate the enum before anything is written (bad
	// value -> error, 400 at the HTTP layer).
	switch req.Requirements.Runtime {
	case "", "cuda", "rocm", "none":
	default:
		return JobView{}, false, fmt.Errorf("requirements.runtime must be one of cuda|rocm|none (empty = any), got %q", req.Requirements.Runtime)
	}
	// requirements.model / requirements.arch (brief O): capability
	// targeting, replacing ordinal device pinning. Both are free-form
	// strings (model = case-insensitive substring, arch = compute
	// architecture like sm_86/gfx1201) — no enum to check, but they are
	// trimmed so a whitespace-only value counts as "any" and never
	// silently unsatisfies every device.
	req.Requirements.Model = strings.TrimSpace(req.Requirements.Model)
	req.Requirements.Arch = strings.TrimSpace(req.Requirements.Arch)
	// cleanup_orphans defaults TRUE (brief R): an absent field (nil) opts
	// in; only an explicit false disables the post-exit sweep.
	cleanupOrphans := req.CleanupOrphans == nil || *req.CleanupOrphans
	if req.Queue == "" {
		req.Queue = "gpu"
	}
	if req.HostPin != "" {
		req.Requirements.HostPin = req.HostPin
	}
	// Silent-zero guard (brief S): a job whose requirements constrain
	// nothing matches every pool and admits without a meaningful lease
	// (incident job 214). Reject on any non-cpu queue unless the
	// submitter explicitly opted into unconstrained with cpu_only:true.
	// The cpu queue is exempt: zero requirements there is legitimate.
	if !req.CPUOnly && !isCPUQueue(req.Queue) && requirementsZero(req.Requirements) {
		return JobView{}, false, fmt.Errorf("%s", ZeroRequirementsMessage)
	}
	// Pre-flight model-size lint (brief L): scan the command for model
	// paths and compare their local sizes against the declared
	// vram_each_mb. CRITICAL (model bigger than declared vram) rejects
	// with a 400 unless lint_override is set; WARN (path not visible to
	// the broker, e.g. a borg-pinned model) never blocks — the findings
	// ride on the created job as a store_decision {action:'lint'} event.
	// Lint failures internal to Check degrade to a skipped lint: pre-flight
	// validation must never break submission.
	findings, _ := lint.Check(req.Command, req.Requirements)
	if findings.HasCritical() && !req.LintOverride {
		return JobView{}, false, fmt.Errorf("submit lint: %s", strings.Join(findings.Messages(lint.LevelCritical), "; "))
	}
	// Pre-flight usable-idle-free gate (issue #7, owner ruling
	// 2026-12-17): reject at submit time a vram_each_mb above the best
	// ceiling any candidate card could ever offer. Ceiling = the card's
	// observed idle free when empty, plus the declared VRAM of jobs
	// already placed on it (released by the time this job is admitted),
	// so dual-tenancy sharing stays legal. Unknown never rejects: stale
	// probe, foreign-occupied candidate cards, empty pools, and
	// non-GPU jobs all pass through to the scheduler. lint_override is
	// the documented bypass for the whole submit-lint family.
	if !req.LintOverride && s.Sched != nil {
		if ceiling, bestExt, known := s.Sched.UsableVRAMCeiling(req.Requirements); known && req.Requirements.VRAMEachMB > ceiling {
			return JobView{}, false, fmt.Errorf(
				"submit lint: vram_each_mb=%d exceeds what the fleet can ever offer: emptiest candidate %s has %dMB usable idle free (current free + VRAM released by running placements); lower --vram to <= %d or target a bigger card (model/arch/runtime); lint_override:true bypasses",
				req.Requirements.VRAMEachMB, bestExt, ceiling, ceiling)
		}
	}
	now := time.Now().UTC().Unix()
	job := store.Job{
		IdempotencyKey: req.IdempotencyKey,
		Queue:          req.Queue,
		Req:            req.Requirements,
		Command:        req.Command,
		EstDurationS:   req.EstDurationS,
		DeadlineS:      req.DeadlineS,
		StallAfterS:    req.StallAfterS,
		NotBefore:      req.NotBefore,
		DependsOn:      req.DependsOn,
		MayPreemptTags: req.MayPreemptTags,
		Priority:       req.Priority,
		Submitter:      req.Submitter,
		NotifyURL:      notifyURL,
		CleanupOrphans: cleanupOrphans,
		ForeignPolicy:  req.ForeignPolicy,
		State:          "queued",
		QueuedAt:       now,
		CreatedAt:      now,
	}
	// Top-level fields win; server.go's decoder already folds a
	// requirements-level foreign_policy/fit_margin_mb into the request
	// when the top-level copy is absent (the SPA echoes both positions).
	if req.FitMarginMB != nil {
		job.FitMarginMB = *req.FitMarginMB
	}
	id, err := s.St.CreateJob(job)
	if err != nil {
		return JobView{}, false, fmt.Errorf("api: SubmitJob: %w", err)
	}
	// Idempotency hit detection: every fresh submit records a
	// job_submitted event; an idempotency hit returns an existing row
	// whose event log predates this call.
	events, _ := s.St.EventsFor("job", id)
	dup := len(events) > 0
	if !dup {
		_ = s.St.AddEvent(store.Event{
			Ts: now, Actor: req.Submitter, Type: "job_submitted",
			EntityType: "job", EntityID: id,
			Detail: map[string]any{"queue": req.Queue, "submitter": req.Submitter},
		})
		// Flat-key normalization (brief S): the HTTP decoder lifted top-
		// level requirement keys into requirements before SubmitJob ran;
		// leave a broker-log trace so the lift is never invisible.
		if req.NormalizedFlat {
			_ = s.St.AddEvent(store.Event{
				Ts: now, Actor: req.Submitter, Type: "store_decision",
				EntityType: "job", EntityID: id,
				Detail: map[string]any{"action": "normalized", "reason": "flat_requirements"},
			})
		}
		// Lint findings (brief L): a job accepted despite findings (WARN
		// path, or CRITICAL bypassed via lint_override) carries them in
		// the audit log so the size mismatch is never invisible.
		if findings.HasFindings() {
			_ = s.St.AddEvent(store.Event{
				Ts: now, Actor: req.Submitter, Type: "store_decision",
				EntityType: "job", EntityID: id,
				Detail: map[string]any{"action": "lint", "findings": findings.Items},
			})
		}
	}
	v, err := s.jobView(id)
	if err != nil {
		return JobView{}, false, err
	}
	return v, dup, nil
}

// GetJob returns the full record incl. events, or nil when unknown.
func (s *Service) GetJob(id int64) (*JobView, error) {
	if _, err := s.St.GetJob(id); err != nil {
		return nil, err // store error text carries "not found"
	}
	v, err := s.jobView(id)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// ListJobs returns job views for the given state/queue filters ("" =
// wildcard), in FIFO order for queues (queued_at, id) and id order
// otherwise.
func (s *Service) ListJobs(state, queue string) ([]JobView, error) {
	jobs, err := s.St.ListJobs(state, queue)
	if err != nil {
		return nil, fmt.Errorf("api: ListJobs: %w", err)
	}
	if state == "" || state == "queued" {
		sort.SliceStable(jobs, func(i, k int) bool {
			if jobs[i].QueuedAt != jobs[k].QueuedAt {
				return jobs[i].QueuedAt < jobs[k].QueuedAt
			}
			return jobs[i].ID < jobs[k].ID
		})
	}
	out := make([]JobView, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, JobView{Job: j})
	}
	return out, nil
}

// jobView loads the job row plus its event log.
func (s *Service) jobView(id int64) (JobView, error) {
	j, err := s.St.GetJob(id)
	if err != nil {
		return JobView{}, fmt.Errorf("api: GetJob(%d): %w", id, err)
	}
	events, err := s.St.EventsFor("job", id)
	if err != nil {
		return JobView{}, fmt.Errorf("api: GetJob(%d): events: %w", id, err)
	}
	return JobView{Job: *j, Events: events}, nil
}

// notFound reports whether err is a store not-found error (used by the
// HTTP layer to pick 404 over 500).
func notFound(err error) bool {
	return err != nil && containsNotFound(err.Error())
}

func containsNotFound(s string) bool {
	for i := 0; i+8 <= len(s); i++ {
		if s[i:i+9] == "not found" {
			return true
		}
	}
	return len(s) >= 9 && s[len(s)-9:] == "not found"
}

// Estimate returns the scheduler's queue projection for jobID.
func (s *Service) Estimate(jobID int64) (scheduler.Estimate, error) {
	return s.Sched.Estimate(jobID)
}

// CancelJob cancels jobID on behalf of actor (queued: removed; running:
// TERM then KILL after grace via the PollOnce machinery).
func (s *Service) CancelJob(id int64, actor string) error {
	return s.Sched.Cancel(context.Background(), id, actor)
}

// Move reorders jobID to position (1-based) within its queue; the store
// records the job_reordered event with the actor.
func (s *Service) Move(jobID, position int64, actor string) error {
	if actor == "" {
		actor = "api"
	}
	return s.St.Reorder(jobID, position, actor, time.Now().UTC().Unix())
}

// Logs reads the on-target log of jobID from offset: data plus new offset.
func (s *Service) Logs(jobID int64, offset int64) ([]byte, int64, error) {
	return s.Sched.ReadLog(context.Background(), jobID, offset)
}

// Why returns the last admission-refusal reason plus its concrete detail.
// A queued job with no recorded refusal is run through one AdmitOnce pass
// first so the endpoint reflects the current schedulability (read-only
// effect: the refusal is evaluated fresh, jobs that fit get admitted and
// the scheduler's real machinery does the rest).
func (s *Service) Why(jobID int64) (string, string, error) {
	if _, err := s.St.GetJob(jobID); err != nil {
		return "", "", fmt.Errorf("api: Why(%d): %w", jobID, err)
	}
	reason, err := s.Sched.WhyNotScheduled(jobID)
	if err != nil {
		return "", "", fmt.Errorf("api: Why(%d): %w", jobID, err)
	}
	if reason == "" {
		if j, err := s.St.GetJob(jobID); err == nil && j.State == "queued" {
			_, _ = s.Sched.AdmitOnce(context.Background(), time.Now().UTC().Unix())
			reason, _ = s.Sched.WhyNotScheduled(jobID)
		}
	}
	detail, err := s.Sched.WhyDetail(jobID)
	if err != nil {
		return "", "", fmt.Errorf("api: Why(%d): detail: %w", jobID, err)
	}
	return reason, detail, nil
}

// ---------------------------------------------------------------- fleet

// Hosts lists all registered hosts.
func (s *Service) Hosts() ([]store.Host, error) {
	return s.St.ListHosts()
}

// RegisterHostRequest is the POST /v1/hosts body.
type RegisterHostRequest struct {
	Name      string   `json:"name"`
	SSHTarget string   `json:"ssh_target"`
	SSHPort   int      `json:"ssh_port,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	Actor     string   `json:"actor,omitempty"`
	ProbeNow  *bool    `json:"probe_now,omitempty"` // default true
}

// RegisterHost upserts a host and probes it immediately (scheduler
// RegisterHost: upsert + probe + device upserts + state up).
func (s *Service) RegisterHost(req RegisterHostRequest) (store.Host, error) {
	if req.Name == "" || req.SSHTarget == "" {
		return store.Host{}, fmt.Errorf("api: RegisterHost: name and ssh_target are required")
	}
	port := req.SSHPort
	if port == 0 {
		port = 22
	}
	h := store.Host{
		Name:           req.Name,
		SSHTarget:      req.SSHTarget,
		SSHPort:        port,
		Tags:           req.Tags,
		State:          "unreachable",
		ProbeIntervalS: 60,
	}
	if err := s.Sched.RegisterHost(h); err != nil {
		return store.Host{}, fmt.Errorf("api: RegisterHost(%s): %w", req.Name, err)
	}
	created, err := s.St.GetHost(req.Name)
	if err != nil {
		return store.Host{}, fmt.Errorf("api: RegisterHost(%s): read back: %w", req.Name, err)
	}
	_ = s.St.AddEvent(store.Event{
		Ts: time.Now().Unix(), Actor: req.Actor, Type: "store_decision",
		EntityType: "host", EntityID: created.ID,
		Detail: map[string]any{"action": "host_registered", "ssh_target": req.SSHTarget},
	})
	return *created, nil
}

// Devices lists the full device inventory with the fence overlay applied:
// a device under an active fence (or fenced at the device row) reports
// fenced:true point-in-time.
func (s *Service) Devices() ([]store.Device, error) {
	devices, err := s.St.ListDevices()
	if err != nil {
		return nil, fmt.Errorf("api: Devices: %w", err)
	}
	fences, err := s.St.ActiveFences()
	if err != nil {
		return nil, fmt.Errorf("api: Devices: fences: %w", err)
	}
	fenced := make(map[string]bool)
	for _, f := range fences {
		for _, ext := range f.DeviceIDs {
			fenced[ext] = true
		}
	}
	for i := range devices {
		if fenced[devices[i].ExtID] {
			devices[i].Fenced = true
		}
	}
	return devices, nil
}

// Beat records a progress heartbeat for jobID on behalf of actor (watchdog
// stall input). Unknown job -> not-found error (404-mapped by the HTTP
// layer); the beat is audited as a store_decision event.
func (s *Service) Beat(id int64, actor string) error {
	if actor == "" {
		actor = "api"
	}
	now := time.Now().UTC().Unix()
	if err := s.Sched.Beat(id, now); err != nil {
		if strings.Contains(err.Error(), "not found") {
			return fmt.Errorf("api: Beat(%d): job not found", id)
		}
		return fmt.Errorf("api: Beat(%d): %w", id, err)
	}
	_ = s.St.AddEvent(store.Event{
		Ts: now, Actor: actor, Type: "store_decision",
		EntityType: "job", EntityID: id,
		Detail: map[string]any{"action": "beat", "ts": now},
	})
	return nil
}

// DeviceConfig updates operator-owned device configuration (max_concurrent
// and tags) for the device with the given external id. maxConcurrent <= 0
// and nil tags leave the stored values untouched. Unknown ext id -> an
// error carrying "not found" (404-mapped by the HTTP layer).
func (s *Service) DeviceConfig(extID string, maxConcurrent int, tags []string, actor string) error {
	if actor == "" {
		actor = "api"
	}
	if err := s.St.UpdateDeviceConfig(extID, maxConcurrent, tags); err != nil {
		if strings.Contains(err.Error(), "no such device") {
			return fmt.Errorf("api: DeviceConfig(%q): device not found", extID)
		}
		return fmt.Errorf("api: DeviceConfig(%q): %w", extID, err)
	}
	detail := map[string]any{"action": "device_config", "ext_id": extID}
	if maxConcurrent > 0 {
		detail["max_concurrent"] = maxConcurrent
	}
	if tags != nil {
		detail["tags"] = tags
	}
	_ = s.St.AddEvent(store.Event{
		Ts: time.Now().UTC().Unix(), Actor: actor, Type: "store_decision",
		EntityType: "device", EntityID: 0, Detail: detail,
	})
	return nil
}

// ---------------------------------------------------------------- leases

// Leases lists lease rows for the GET /v1/leases route. state "" returns
// ALL states (held|released|revoked|expired — the contract: the UI filters
// client-side); a non-empty state filters to that state.
func (s *Service) Leases(state string) ([]store.Lease, error) {
	leases, err := s.St.ListLeases(state)
	if err != nil {
		return nil, fmt.Errorf("api: Leases: %w", err)
	}
	return leases, nil
}

// AcquireLease creates a held lease and returns its id. expiresInSeconds
// (optional) stamps a TTL on the lease via SetLeaseExpiry; nil = no TTL.
func (s *Service) AcquireLease(holder string, deviceIDs, tags []string, expiresInSeconds *int64) (int64, error) {
	if holder == "" {
		return 0, fmt.Errorf("api: AcquireLease: holder required")
	}
	now := time.Now().UTC().Unix()
	var expiresAt *int64
	if expiresInSeconds != nil && *expiresInSeconds > 0 {
		e := now + *expiresInSeconds
		expiresAt = &e
	}
	id, err := s.St.CreateLease(store.Lease{
		Holder:     holder,
		DeviceIDs:  deviceIDs,
		Tags:       tags,
		AcquiredAt: now,
		State:      "held",
	})
	if err != nil {
		return 0, fmt.Errorf("api: AcquireLease: %w", err)
	}
	if expiresAt != nil {
		if err := s.St.SetLeaseExpiry(id, *expiresAt); err != nil {
			return 0, fmt.Errorf("api: AcquireLease(%d): expiry: %w", id, err)
		}
	}
	return id, nil
}

// ReleaseLease transitions a held lease to the given terminal state
// ("released"; the scheduler revokes with "revoked"). actor (issue #8)
// labels the audit event; empty falls back to "api".
func (s *Service) ReleaseLease(id int64, to, actor string) error {
	if to == "" {
		to = "released"
	}
	if actor == "" {
		actor = "api"
	}
	ts := time.Now().UTC().Unix()
	if err := s.St.ReleaseLease(id, to, ts); err != nil {
		return err
	}
	// Same-event-family rule as lease_renewed: the manual release rides
	// the store_decision channel (the event CHECK enum has no
	// lease_released), with action='lease_released' for grep-ability.
	_ = s.St.AddEvent(store.Event{
		Ts: ts, Actor: actor, Type: "store_decision",
		EntityType: "lease", EntityID: id,
		Detail: map[string]any{"action": "lease_released", "reason": to},
	})
	return nil
}

// RenewLease is the lease keepalive (brief T): it stamps
// last_activity_at = now so the idle-expiry sweep (LeaseIdleS, default
// 600 s) does not expire the hold, and records the lease_renewed audit
// event. Leases without any renew/job/probe-usage evidence auto-expire.
// actor (issue #8) names the keepalive's caller on the event.
func (s *Service) RenewLease(id int64, actor string) error {
	if actor == "" {
		actor = "api"
	}
	leases, err := s.St.ActiveLeases()
	if err != nil {
		return fmt.Errorf("api: RenewLease(%d): %w", id, err)
	}
	for _, l := range leases {
		if l.ID == id {
			if err := s.St.TouchLease(id, time.Now().UTC().Unix()); err != nil {
				return fmt.Errorf("api: RenewLease(%d): touch: %w", id, err)
			}
			_ = s.St.AddEvent(store.Event{
				Ts: time.Now().UTC().Unix(), Actor: actor, Type: "lease_renewed",
				EntityType: "lease", EntityID: id, Detail: map[string]any{"holder": l.Holder},
			})
			return nil
		}
	}
	return fmt.Errorf("api: RenewLease(%d): lease not held", id)
}

// ---------------------------------------------------------------- fences

// SetFence places deviceIDs under an administrative hold and returns the
// fence id. until (unix s UTC) is optional.
func (s *Service) SetFence(deviceIDs []string, reason, actor string, until *int64) (int64, error) {
	if len(deviceIDs) == 0 {
		return 0, fmt.Errorf("api: SetFence: device_ids required")
	}
	if actor == "" {
		actor = "api"
	}
	id, err := s.St.SetFence(store.Fence{
		DeviceIDs: deviceIDs,
		Reason:    reason,
		Actor:     actor,
		Until:     until,
	})
	if err != nil {
		return 0, fmt.Errorf("api: SetFence: %w", err)
	}
	_ = s.St.AddEvent(store.Event{
		Ts: time.Now().UTC().Unix(), Actor: actor, Type: "fence_set",
		EntityType: "fence", EntityID: id,
		Detail: map[string]any{"devices": deviceIDs, "reason": reason},
	})
	return id, nil
}

// ClearFence lifts the fence with the given id (409-mapped when
// inactive). actor (issue #8): the store emits its historical
// fence_cleared row (frozen contract); when a named caller clears, the
// api layers a store_decision {action:'fence_cleared_by'} event carrying
// the true actor + transport, so the audit names who pressed the button.
func (s *Service) ClearFence(id int64, actor string) error {
	ts := time.Now().UTC().Unix()
	if err := s.St.ClearFence(id, ts); err != nil {
		return err
	}
	if actor != "" && actor != "api" {
		_ = s.St.AddEvent(store.Event{
			Ts: ts, Actor: actor, Type: "store_decision",
			EntityType: "fence", EntityID: id,
			Detail: map[string]any{"action": "fence_cleared_by", "reason": "cleared"},
		})
	}
	return nil
}

// Fences lists fence rows for the GET /v1/fences route. state "" returns
// ALL rows (active + cleared history; the UI filters client-side); a
// non-empty state ("active"/"cleared") filters to that state.
func (s *Service) Fences(state string) ([]store.Fence, error) {
	fences, err := s.St.AllFences(state)
	if err != nil {
		return nil, fmt.Errorf("api: Fences: %w", err)
	}
	return fences, nil
}

// ---------------------------------------------------------------- events

// Events returns the event log for an entity.
func (s *Service) Events(entityType string, entityID int64) ([]store.Event, error) {
	return s.St.EventsFor(entityType, entityID)
}

// ---------------------------------------------------------------- serve loop

// ServeLoop ticks the scheduler: AdmitOnce + PollOnce every PollIntervalS
// and host probes every ProbeIntervalS, until ctx is canceled.
func (s *Service) ServeLoop(ctx context.Context) error {
	poll := s.Sched.PollInterval()
	probe := s.Sched.ProbeInterval()

	pollT := time.NewTicker(poll)
	defer pollT.Stop()
	probeT := time.NewTicker(probe)
	defer probeT.Stop()

	// Notify worker (brief H): pushes terminal-state jobs with a notify_url
	// to their webhook every notifyTick; stops with ctx.
	go s.notifyLoop(ctx)

	doPoll := func() {
		now := time.Now().UTC().Unix()
		if _, err := s.Sched.AdmitOnce(ctx, now); err != nil {
			fmt.Printf("api: ServeLoop: AdmitOnce: %v\n", err)
		}
		if err := s.Sched.PollOnce(ctx, now); err != nil {
			fmt.Printf("api: ServeLoop: PollOnce: %v\n", err)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pollT.C:
			doPoll()
		case <-probeT.C:
			hosts, err := s.St.ListHosts()
			if err != nil {
				fmt.Printf("api: ServeLoop: ListHosts: %v\n", err)
				continue
			}
			for _, h := range hosts {
				if h.ProbeIntervalS <= 0 || h.State == "retired" {
					continue
				}
				// Issue #9 belt: a network-level hang (dead TCP, ssh
				// channel never closing) must not starve the sequential
				// probe loop for the OTHER hosts. The transport-side
				// `timeout 15` bounds hung GPU tools; this bounds the
				// whole per-host probe. 90s exceeds any healthy probe
				// (all sections are timeout-15-bounded + fast sysctl).
				pctx, pcancel := context.WithTimeout(ctx, 90*time.Second)
				err := s.Sched.RegisterHostCtx(pctx, h)
				pcancel()
				if err != nil {
					fmt.Printf("api: ServeLoop: probe %s: %v\n", h.Name, err)
				}
			}
		}
	}
}
