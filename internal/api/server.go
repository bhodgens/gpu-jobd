package api

// server.go wires the Service facade to the HTTP routes of docs/api.md.
// Handlers carry no business logic: they decode, delegate, encode.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"gpu-jobd/internal/store"
)

// NewServer returns an *http.Server with the /v1 routes wired to svc,
// plus the web UI endpoints of web-contract.md (see web.go): /login,
// /logout, the embedded SPA under /, and the auth-gated /web/api/*
// proxy. Raw /v1/* stays unauthenticated for CLI/MCP clients. It does
// NOT listen: callers run ListenAndServe themselves (tests use the
// Handler with httptest).
func NewServer(svc *Service, addr string) *http.Server {
	// apiMux carries the public /v1 route table; the outer mux re-exports
	// it verbatim (raw /v1/* for CLI/MCP) and also uses it as the
	// in-process target of the auth-gated /web/api proxy, so the SPA
	// never makes a real network hop.
	mux := http.NewServeMux()
	apiMux := http.NewServeMux()

	apiMux.HandleFunc("POST /v1/jobs", svc.handleJobSubmit)
	apiMux.HandleFunc("GET /v1/jobs", svc.handleJobList)
	apiMux.HandleFunc("GET /v1/jobs/{id}", svc.handleJobGet)
	apiMux.HandleFunc("GET /v1/jobs/{id}/estimate", svc.handleJobEstimate)
	apiMux.HandleFunc("POST /v1/jobs/{id}/cancel", svc.handleJobCancel)
	apiMux.HandleFunc("POST /v1/jobs/{id}/beat", svc.handleJobBeat)
	apiMux.HandleFunc("POST /v1/jobs/{id}/move", svc.handleJobMove)
	apiMux.HandleFunc("GET /v1/jobs/{id}/logs", svc.handleJobLogs)
	apiMux.HandleFunc("GET /v1/jobs/{id}/why", svc.handleJobWhy)
	apiMux.HandleFunc("GET /v1/events", svc.handleEvents)
	apiMux.HandleFunc("GET /v1/hosts", svc.handleHosts)
	apiMux.HandleFunc("POST /v1/hosts", svc.handleHostRegister)
	apiMux.HandleFunc("GET /v1/devices", svc.handleDevices)
	apiMux.HandleFunc("POST /v1/devices/{ext_id}/config", svc.handleDeviceConfig)
	apiMux.HandleFunc("POST /v1/leases", svc.handleLeaseAcquire)
	apiMux.HandleFunc("GET /v1/leases", svc.handleLeaseList)
	apiMux.HandleFunc("POST /v1/leases/{id}/release", svc.handleLeaseRelease)
	apiMux.HandleFunc("POST /v1/leases/{id}/renew", svc.handleLeaseRenew)
	apiMux.HandleFunc("POST /v1/fences", svc.handleFenceSet)
	apiMux.HandleFunc("GET /v1/fences", svc.handleFenceList)
	apiMux.HandleFunc("POST /v1/fences/{id}/clear", svc.handleFenceClear)

	// Web UI: sessions, embedded SPA on mux; /web/api proxy via wh.
	wh := svc.mountWeb(mux, apiMux)

	// Top-level dispatcher. Raw /v1/* stays public and unchanged for
	// CLI/MCP clients; /web/api/* is auth-gated then proxied in-process.
	// These prefixes bypass the ServeMux because Go's mux rejects an
	// any-method "/v1/" or "/web/api/" pattern alongside "GET /" as a
	// cross-method conflict.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/"):
			apiMux.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, "/web/api/"):
			wh.serveWeb(w, r)
		default:
			mux.ServeHTTP(w, r)
		}
	})

	return &http.Server{Addr: addr, Handler: handler}
}

// ---------------------------------------------------------------- helpers

// writeJSON encodes v with a 200 status.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// errJSON writes {"error": msg} with the given status.
func errJSON(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// fail maps a Service error to a status: not-found -> 404, conflict ->
// 409, everything else -> 500.
func fail(w http.ResponseWriter, err error) {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "not found"):
		errJSON(w, http.StatusNotFound, msg)
	case strings.Contains(msg, "conflict"), strings.Contains(msg, "not held"),
		strings.Contains(msg, "not active"), strings.Contains(msg, "not queued"):
		errJSON(w, http.StatusConflict, msg)
	default:
		errJSON(w, http.StatusInternalServerError, msg)
	}
}

// pathID decodes the {id} path segment; a bad id is a 400.
func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		errJSON(w, http.StatusBadRequest, fmt.Sprintf("invalid id %q", r.PathValue("id")))
		return 0, false
	}
	return id, true
}

// actorOf extracts the optional actor field from a JSON body.
func actorOf(r *http.Request) string {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return ""
	}
	if a, ok := body["actor"].(string); ok {
		return a
	}
	return ""
}

// resolveActor composes the audit actor identity for a mutating request
// (issue #8): the explicit body actor wins, and when the request arrives
// on an IDENTIFIED transport the actor is suffixed as
// "<actor>:<transport>" — parallel agent sessions all sending "hermes"
// stay distinguishable from each other and from the web operator.
// Transports: X-Jobd-Transport set by the MCP client ("mcp") or the CLI
// ("cli"); the web SPA proxy stamps X-Jobd-Web-User with the login
// username, which also supplies the actor name when the body carries
// none. Requests with no transport marker keep the bare actor (raw curl
// and the historical F11-pinned behavior).
//
// Labeling only — raw /v1 stays public and a caller can always name any
// actor in the body or header; this makes the channel of an action
// truthful, not the name provable.
func resolveActor(r *http.Request, bodyActor string) string {
	transport := ""
	if webUser := r.Header.Get("X-Jobd-Web-User"); webUser != "" {
		transport = "web"
		if bodyActor == "" || bodyActor == "web-ui" {
			bodyActor = webUser
		}
	} else if t := r.Header.Get("X-Jobd-Transport"); t != "" {
		transport = t
	}
	if bodyActor == "" {
		// Client-side session identity (CLI --actor unset, MCP env
		// unset both arrive here as empty): prefer a declared default
		// actor over the anonymous "api".
		bodyActor = r.Header.Get("X-Jobd-Default-Actor")
	}
	if bodyActor == "" {
		bodyActor = "api"
	}
	if transport == "" {
		return bodyActor
	}
	return bodyActor + ":" + transport
}

// ---------------------------------------------------------------- jobs

// requirementsBody mirrors store.Requirements with the snake_case JSON
// keys of docs/api.md (store.Requirements itself carries no tags, so
// decoding it directly would drop vram_each_mb et al). foreign_policy /
// fit_margin_mb (migration 007) are accepted here too for the SPA's
// requirements-level form; the decoder folds them into the top-level
// request fields when those are absent (top-level wins).
type requirementsBody struct {
	GPUs          int      `json:"gpus"`
	VRAMEachMB    int64    `json:"vram_each_mb"`
	MemMB         int64    `json:"mem_mb"`
	CPUs          int      `json:"cpus"`
	Tags          []string `json:"tags"`
	HostPin       string   `json:"host_pin"`
	Runtime       string   `json:"runtime"`
	Model         string   `json:"model"` // brief O: case-insensitive model substring (e.g. "3090", "v100")
	Arch          string   `json:"arch"`  // brief O: compute architecture (e.g. "sm_86", "gfx1201")
	AllowForeign  bool     `json:"allow_foreign"`
	ForeignPolicy string   `json:"foreign_policy"`
	FitMarginMB   *int64   `json:"fit_margin_mb"`
}

// submitBodyIn mirrors SubmitRequest for decoding, with the tagged
// requirements shape above.
type submitBodyIn struct {
	IdempotencyKey string           `json:"idempotency_key"`
	Queue          string           `json:"queue"`
	Requirements   requirementsBody `json:"requirements"`
	HostPin        string           `json:"host_pin"`
	Command        []string         `json:"command"`
	EstDurationS   *int64           `json:"est_duration_s"`
	DeadlineS      *int64           `json:"deadline_s"`
	StallAfterS    *int64           `json:"stall_after_s"`
	NotBefore      *int64           `json:"not_before"`
	DependsOn      *int64           `json:"depends_on"`
	MayPreemptTags []string         `json:"may_preempt_tags"`
	Priority       string           `json:"priority"`
	Submitter      string           `json:"submitter"`
	NotifyURL      string           `json:"notify_url"`
	CleanupOrphans *bool            `json:"cleanup_orphans"` // absent -> nil -> SubmitJob default true (brief R)
	ForeignPolicy  string           `json:"foreign_policy"`
	FitMarginMB    *int64           `json:"fit_margin_mb"`
	CPUOnly        bool             `json:"cpu_only"`      // brief S: validation-only bypass of the zero-req rejection (not persisted)
	LintOverride   bool             `json:"lint_override"` // brief L: validation-only bypass of a CRITICAL model-size lint finding (not persisted)
}

// toSubmitRequest maps the decoded body to the pinned SubmitRequest.
func (b submitBodyIn) toSubmitRequest() SubmitRequest {
	policy := b.ForeignPolicy
	if policy == "" {
		policy = b.Requirements.ForeignPolicy
	}
	margin := b.FitMarginMB
	if margin == nil {
		margin = b.Requirements.FitMarginMB
	}
	return SubmitRequest{
		IdempotencyKey: b.IdempotencyKey,
		Queue:          b.Queue,
		Requirements: store.Requirements{
			GPUs:         b.Requirements.GPUs,
			VRAMEachMB:   b.Requirements.VRAMEachMB,
			MemMB:        b.Requirements.MemMB,
			CPUs:         b.Requirements.CPUs,
			Tags:         b.Requirements.Tags,
			HostPin:      b.Requirements.HostPin,
			Runtime:      b.Requirements.Runtime,
			Model:        b.Requirements.Model,
			Arch:         b.Requirements.Arch,
			AllowForeign: b.Requirements.AllowForeign,
		},
		HostPin:        b.HostPin,
		Command:        b.Command,
		EstDurationS:   b.EstDurationS,
		DeadlineS:      b.DeadlineS,
		StallAfterS:    b.StallAfterS,
		NotBefore:      b.NotBefore,
		DependsOn:      b.DependsOn,
		MayPreemptTags: b.MayPreemptTags,
		Priority:       b.Priority,
		Submitter:      b.Submitter,
		NotifyURL:      b.NotifyURL,
		CleanupOrphans: b.CleanupOrphans,
		ForeignPolicy:  policy,
		FitMarginMB:    margin,
		CPUOnly:        b.CPUOnly,
		LintOverride:   b.LintOverride,
	}
}

func (s *Service) handleJobSubmit(w http.ResponseWriter, r *http.Request) {
	// Strict decode (brief S): read the raw body first so flat top-level
	// requirement keys are visible before the typed decode silently
	// zeroes them (incident job 214).
	var raw map[string]any
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		errJSON(w, http.StatusBadRequest, "decode body: "+err.Error())
		return
	}
	normalized, shapeErr := submitShape(raw)
	if shapeErr != "" {
		errJSON(w, http.StatusBadRequest, shapeErr)
		return
	}
	rebuilt, err := json.Marshal(raw)
	if err != nil {
		errJSON(w, http.StatusBadRequest, "re-encode body: "+err.Error())
		return
	}
	var body submitBodyIn
	if err := json.Unmarshal(rebuilt, &body); err != nil {
		errJSON(w, http.StatusBadRequest, "decode body: "+err.Error())
		return
	}
	req := body.toSubmitRequest()
	req.NormalizedFlat = normalized
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = uuid.NewString()
	}
	view, dup, err := s.SubmitJob(req)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	resp := map[string]any{
		"id":              view.ID,
		"idempotency_key": view.IdempotencyKey,
		"queue":           view.Queue,
		"state":           view.State,
		"duplicate":       dup,
	}
	writeJSON(w, resp)
}

func (s *Service) handleJobGet(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	view, err := s.GetJob(id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, view)
}

func (s *Service) handleJobList(w http.ResponseWriter, r *http.Request) {
	views, err := s.ListJobs(r.URL.Query().Get("state"), r.URL.Query().Get("queue"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, views)
}

func (s *Service) handleJobEstimate(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := s.GetJob(id); err != nil {
		fail(w, err)
		return
	}
	est, err := s.Estimate(id)
	if err != nil {
		fail(w, err)
		return
	}
	resp := map[string]any{
		"position":    est.Position,
		"queue_depth": est.QueueDepth,
	}
	if est.Blockers == nil {
		resp["blockers"] = nil
	} else {
		bs := make([]map[string]any, 0, len(est.Blockers))
		for _, b := range est.Blockers {
			bs = append(bs, map[string]any{"job": b.JobID, "est_remaining_s": b.EstRemainingS})
		}
		resp["blockers"] = bs
	}
	if est.ProjectedStartS != nil {
		resp["projected_start"] = *est.ProjectedStartS
	} else {
		resp["projected_start"] = nil
	}
	writeJSON(w, resp)
}

func (s *Service) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	actor := resolveActor(r, actorOf(r))
	if err := s.CancelJob(id, actor); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "state": "canceling"})
}

func (s *Service) handleJobBeat(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	actor := resolveActor(r, actorOf(r))
	if err := s.Beat(id, actor); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Service) handleJobMove(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var body struct {
		Position int64  `json:"position"`
		Actor    string `json:"actor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, http.StatusBadRequest, "decode body: "+err.Error())
		return
	}
	if err := s.Move(id, body.Position, resolveActor(r, body.Actor)); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "position": body.Position})
}

func (s *Service) handleJobLogs(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := s.GetJob(id); err != nil {
		fail(w, err)
		return
	}
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	data, next, err := s.Logs(id, offset)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "offset": next, "data": string(data)})
}

func (s *Service) handleJobWhy(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := s.GetJob(id); err != nil {
		fail(w, err)
		return
	}
	reason, detail, err := s.Why(id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"reason": reason, "detail": detail})
}

func (s *Service) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entityType := q.Get("entity_type")
	idStr := q.Get("entity_id")
	if entityType == "" || idStr == "" {
		errJSON(w, http.StatusBadRequest, "entity_type and entity_id required")
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		errJSON(w, http.StatusBadRequest, "invalid entity_id")
		return
	}
	events, err := s.Events(entityType, id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, events)
}

// ---------------------------------------------------------------- fleet

func (s *Service) handleHosts(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.Hosts()
	if err != nil {
		fail(w, err)
		return
	}
	// snake_case per docs/api.md conventions (store.Host has no JSON tags).
	out := make([]map[string]any, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, map[string]any{
			"id": h.ID, "name": h.Name, "ssh_target": h.SSHTarget,
			"ssh_port": h.SSHPort, "tags": h.Tags,
			"probe_interval_s": h.ProbeIntervalS, "state": h.State,
			"last_probe_at": h.LastProbeAt,
		})
	}
	writeJSON(w, out)
}

func (s *Service) handleHostRegister(w http.ResponseWriter, r *http.Request) {
	var body RegisterHostRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, http.StatusBadRequest, "decode body: "+err.Error())
		return
	}
	h, err := s.RegisterHost(body)
	if err != nil {
		errJSON(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, h)
}

// deviceView renders one device with snake_case keys (docs/api.md), with
// a boolean fenced flag overlaid from the active-fence set.
type deviceView struct {
	ID                 int64    `json:"id"`
	HostID             int64    `json:"host_id"`
	DeviceKey          string   `json:"device_key"`
	ExtID              string   `json:"ext_id"`
	Kind               string   `json:"kind"`
	Model              string   `json:"model"`
	Runtime            string   `json:"runtime"`
	VRAMTotalMB        *int64   `json:"vram_total_mb"`
	VRAMFreeMB         *int64   `json:"vram_free_mb"`
	CPUCores           *int64   `json:"cpu_cores"`
	MemTotalMB         *int64   `json:"mem_total_mb"`
	Tags               []string `json:"tags"`
	MaxConcurrent      int      `json:"max_concurrent"`
	Fenced             bool     `json:"fenced"`
	ForeignOccupied    bool     `json:"foreign_occupied"`
	ForeignPIDs        string   `json:"foreign_pids"`
	State              string   `json:"state"`
	LastSeenPidSummary string   `json:"last_seen_pid_summary"`
	LastProbeAt        *int64   `json:"last_probe_at"`
	ProbeStale         bool     `json:"probe_stale"`
}

// toDeviceViews maps devices for JSON output.
func toDeviceViews(devices []store.Device) []deviceView {
	out := make([]deviceView, 0, len(devices))
	for _, d := range devices {
		tags := d.Tags
		if tags == nil {
			tags = []string{}
		}
		out = append(out, deviceView{
			ID: d.ID, HostID: d.HostID, DeviceKey: d.DeviceKey, ExtID: d.ExtID,
			Kind: d.Kind, Model: d.Model, Runtime: d.Runtime,
			VRAMTotalMB: d.VRAMTotalMB, VRAMFreeMB: d.VRAMFreeMB,
			CPUCores: d.CPUCores, MemTotalMB: d.MemTotalMB,
			Tags: tags, MaxConcurrent: d.MaxConcurrent, Fenced: d.Fenced,
			ForeignOccupied: d.ForeignOccupied, ForeignPIDs: d.LastSeenPidSummary,
			State: d.State, LastSeenPidSummary: d.LastSeenPidSummary,
			LastProbeAt: d.LastProbeAt,
			// probe_stale: the scheduler marked the host's devices stale
			// (probe failure), or a foreign mark exists with no probe
			// timestamp to age it against.
			ProbeStale: d.State == "stale" || (d.LastProbeAt == nil && d.ForeignOccupied),
		})
	}
	return out
}

func (s *Service) handleDevices(w http.ResponseWriter, r *http.Request) {
	devices, err := s.Devices()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, toDeviceViews(devices))
}

// handleDeviceConfig serves POST /v1/devices/{ext_id}/config: operator
// updates of max_concurrent/tags. Unknown ext id -> 404.
func (s *Service) handleDeviceConfig(w http.ResponseWriter, r *http.Request) {
	extID := r.PathValue("ext_id")
	if extID == "" {
		errJSON(w, http.StatusBadRequest, "ext_id required")
		return
	}
	var body struct {
		MaxConcurrent *int     `json:"max_concurrent"`
		Tags          []string `json:"tags"`
		Actor         string   `json:"actor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, http.StatusBadRequest, "decode body: "+err.Error())
		return
	}
	mc := 0
	if body.MaxConcurrent != nil {
		mc = *body.MaxConcurrent
	}
	if err := s.DeviceConfig(extID, mc, body.Tags, resolveActor(r, body.Actor)); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"ext_id": extID, "ok": true})
}

// ---------------------------------------------------------------- leases

func (s *Service) handleLeaseAcquire(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Holder     string   `json:"holder"`
		DeviceIDs  []string `json:"device_ids"`
		Tags       []string `json:"tags"`
		ExpiresInS *int64   `json:"expires_in_s"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, http.StatusBadRequest, "decode body: "+err.Error())
		return
	}
	id, err := s.AcquireLease(body.Holder, body.DeviceIDs, body.Tags, body.ExpiresInS)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	resp := map[string]any{"id": id}
	if body.ExpiresInS != nil && *body.ExpiresInS > 0 {
		resp["expires_at"] = time.Now().UTC().Unix() + *body.ExpiresInS
	} else {
		resp["expires_at"] = nil
	}
	writeJSON(w, resp)
}

func (s *Service) handleLeaseRelease(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	actor := resolveActor(r, actorOf(r))
	if err := s.ReleaseLease(id, "released", actor); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "state": "released"})
}

func (s *Service) handleLeaseRenew(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	actor := resolveActor(r, actorOf(r))
	if err := s.RenewLease(id, actor); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "state": "held"})
}

// handleLeaseList serves GET /v1/leases?state=held: ALL lease states by
// default (held|released|revoked|expired — the SPA filters client-side).
func (s *Service) handleLeaseList(w http.ResponseWriter, r *http.Request) {
	leases, err := s.Leases(r.URL.Query().Get("state"))
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]map[string]any, 0, len(leases))
	for _, l := range leases {
		tags := l.Tags
		if tags == nil {
			tags = []string{}
		}
		devs := l.DeviceIDs
		if devs == nil {
			devs = []string{}
		}
		out = append(out, map[string]any{
			"id":               l.ID,
			"holder":           l.Holder,
			"device_ids":       devs,
			"tags":             tags,
			"acquired_at":      l.AcquiredAt,
			"released_at":      l.ReleasedAt,
			"expires_at":       l.ExpiresAt,
			"last_activity_at": l.LastActivityAt,
			"state":            l.State,
		})
	}
	writeJSON(w, out)
}

// ---------------------------------------------------------------- fences

func (s *Service) handleFenceSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceIDs []string `json:"device_ids"`
		Reason    string   `json:"reason"`
		Actor     string   `json:"actor"`
		Until     *int64   `json:"until"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, http.StatusBadRequest, "decode body: "+err.Error())
		return
	}
	id, err := s.SetFence(body.DeviceIDs, body.Reason, resolveActor(r, body.Actor), body.Until)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]any{"id": id})
}

func (s *Service) handleFenceClear(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.ClearFence(id, resolveActor(r, actorOf(r))); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "state": "cleared"})
}

// handleFenceList serves GET /v1/fences?state=active: ALL fence rows by
// default (active + cleared/expired history; the SPA filters client-side).
func (s *Service) handleFenceList(w http.ResponseWriter, r *http.Request) {
	fences, err := s.Fences(r.URL.Query().Get("state"))
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]map[string]any, 0, len(fences))
	for _, f := range fences {
		devs := f.DeviceIDs
		if devs == nil {
			devs = []string{}
		}
		out = append(out, map[string]any{
			"id":         f.ID,
			"device_ids": devs,
			"reason":     f.Reason,
			"actor":      f.Actor,
			"created_at": f.CreatedAt,
			"until":      f.Until,
			"cleared_at": f.ClearedAt,
			"state":      f.State,
		})
	}
	writeJSON(w, out)
}
