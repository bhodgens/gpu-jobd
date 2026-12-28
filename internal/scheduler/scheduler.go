// Package scheduler implements contract C3: the admission engine over the
// C1 store and C2 transport seams (leaf 03-scheduler/01-core.md).
//
// AdmitOnce walks each queue in FIFO order, admits jobs that fit (VRAM,
// fences, max_concurrent, leases, host pin), applies the backfill guard,
// and records store_decision events with stable reason strings.
// PollOnce launches admitted jobs, polls running ones to a terminal state,
// and records duration samples for signature-based ETA.
package scheduler

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

// Options tunes the scheduler loop. Zero values are replaced with the
// documented defaults by New.
type Options struct {
	ProbeIntervalS int
	PollIntervalS  int
	GraceTermS     int
	Backfill       bool
	// StaleProbeS is the max age (seconds) of a device's last successful
	// probe for its foreign-occupancy verdict to be trusted as
	// "foreign_work". Older (or never-stamped) occupancy data still refuses
	// the device fail-safe but reports the stable reason "probe_stale"
	// (issue #94). Default 300.
	StaleProbeS int
	// LeaseIdleS is the idle-lease expiry window in seconds (brief T): a
	// held lease with no activity evidence (renew, running job on its
	// devices, or probe-reported device usage) for longer than this is
	// auto-expired by the PollOnce sweep. 0 (the zero value) and negative
	// DISABLE the idle check (the expires_at TTL sweep keeps running); the
	// serve wiring reads JOBD_LEASE_IDLE_S with a documented default of
	// 600 (10 min).
	LeaseIdleS int
	// IdleLoad1 is the host load1 above which a cpu_pool device counts as
	// busy activity evidence for its held leases (brief T). Default 1.0.
	IdleLoad1 float64
	// IdleVRAMMarginMB is how much VRAM draw-down below vram_total_mb a
	// gpu device must show before it counts as busy activity evidence
	// (brief T; small resident allocations under the margin are noise).
	// Default 256.
	IdleVRAMMarginMB int64
}

// Blocker describes one job standing between a queued job and the front of
// its queue, with an estimate of its remaining runtime.
type Blocker struct {
	JobID         int64
	EstRemainingS int64
}

// Estimate is the ETA projection for a queued job (02-gates-eta lands the
// real computation; the zero value is a compiling stub for now).
type Estimate struct {
	Position        int
	QueueDepth      int
	Blockers        []Blocker
	ProjectedStartS *int64
}

// Scheduler is the C3 admission engine. It holds only interfaces.
type Scheduler struct {
	st  store.Store
	tp  transport.Transport
	opt Options

	// why records the last admission-refusal reason per job from the
	// stable set ("no_fit", "fenced", "not_before", "depends_on",
	// "blocked_by_lease", "foreign_work", "probe_stale", "foreign_fit",
	// "runtime_mismatch", "capability_mismatch", "unsatisfiable");
	// whyDetail the concrete store-derived detail (02-gates-eta owns that
	// surface).
	why       map[int64]string
	whyDetail map[int64]string

	// lastRefusal records the refusal reason whose store_decision event was
	// last written per job (brief N). Refusal events are emitted only on a
	// reason CHANGE: the serve loop re-evaluates every blocked job on
	// every tick, and writing one event per tick produced 14,145 identical
	// no_fit rows on one job in 12.5h (incident: 1.2MB job_status
	// payload). Memory-only map, like canceling — a broker restart may
	// re-record one event per job, which is fine.
	lastRefusal map[int64]string

	// canceling records jobs the user canceled while running (via Cancel,
	// internal/scheduler/cancel.go); PollOnce settles them to canceled.
	cancelMu  sync.Mutex
	canceling map[int64]bool

	// wdPending records watchdog escalations in flight (TERM sent, awaiting
	// observed death or the KILL grace deadline); see watchdog.go.
	wdMu      sync.Mutex
	wdPending map[int64]wdPending

	// groupKills records in-flight orphan-cleanup escalations (TERM sent
	// to the exited job's process group, KILL pending after GraceTermS);
	// see orphan.go. In-memory only — not durable across broker restart.
	groupMu    sync.Mutex
	groupKills map[int64]groupCleanupPending
}

// New returns a Scheduler over st and tp, applying option defaults.
func New(st store.Store, tp transport.Transport, opts Options) *Scheduler {
	if opts.ProbeIntervalS <= 0 {
		opts.ProbeIntervalS = 60
	}
	if opts.PollIntervalS <= 0 {
		opts.PollIntervalS = 5
	}
	if opts.GraceTermS <= 0 {
		opts.GraceTermS = 10
	}
	if opts.StaleProbeS <= 0 {
		opts.StaleProbeS = 300
	}
	// LeaseIdleS is deliberately NOT defaulted here: 0 means DISABLED
	// (brief T), so a zero-value Options keeps today's lease semantics.
	// The serve wiring supplies the documented default of 600 via
	// JOBD_LEASE_IDLE_S. Negative values clamp to disabled.
	if opts.LeaseIdleS < 0 {
		opts.LeaseIdleS = 0
	}
	if opts.IdleLoad1 <= 0 {
		opts.IdleLoad1 = 1.0
	}
	if opts.IdleVRAMMarginMB <= 0 {
		opts.IdleVRAMMarginMB = 256
	}
	return &Scheduler{st: st, tp: tp, opt: opts, why: make(map[int64]string), whyDetail: make(map[int64]string), lastRefusal: make(map[int64]string), canceling: make(map[int64]bool), wdPending: make(map[int64]wdPending), groupKills: make(map[int64]groupCleanupPending)}
}

// WhyNotScheduled lives in gates.go (02-gates-eta) alongside WhyDetail;
// it returns the last recorded stable refusal reason for jobID.

// logDirRoot is overridable for tests; production uses ~/.gpu-jobd/logs.
var logDirRoot = func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), ".gpu-jobd", "logs")
	}
	return filepath.Join(home, ".gpu-jobd", "logs")
}

// logPathFor composes the documented log path for a job: ~/.gpu-jobd/logs
// /<jobid>.log (done marker: <log>.done). The "~/..." form is deliberate:
// transport maps it to the TARGET's $HOME, so the broker can run on any
// host (macOS or Linux) without its own absolute path leaking onto remotes.
func logPathFor(jobID int64) string {
	return path.Join("~", ".gpu-jobd", "logs", fmt.Sprintf("%d.log", jobID))
}

// logEvent appends an audit event and makes emission failures VISIBLE on
// stderr instead of swallowing them: a silently dropped audit row (e.g. a
// future event-type CHECK drift) must never vanish unnoticed (audit fix #1).
func (s *Scheduler) logEvent(e store.Event) {
	if err := s.st.AddEvent(e); err != nil {
		fmt.Fprintf(os.Stderr, "jobd: AddEvent: %v\n", err)
	}
}

// RegisterHost upserts the host row, probes it once via the transport,
// upserts one gpu device per DeviceReport plus a cpu_pool device, and marks
// the host up.
func (s *Scheduler) RegisterHost(h store.Host) error {
	return s.RegisterHostCtx(context.Background(), h)
}

// RegisterHostCtx is RegisterHost with a caller-supplied probe context
// (issue #9): the ServeLoop bounds each per-host probe so a wedged ssh
// channel on one host cannot starve the sequential loop for the others.
func (s *Scheduler) RegisterHostCtx(ctx context.Context, h store.Host) error {
	id, err := s.st.UpsertHost(h)
	if err != nil {
		return fmt.Errorf("scheduler: RegisterHost(%s): %w", h.Name, err)
	}
	now := time.Now().Unix()
	ref := transport.HostRef{Name: h.Name, SSHTarget: h.SSHTarget, Port: h.SSHPort}
	inv, err := s.tp.Probe(ctx, ref)
	if err != nil {
		_ = s.st.SetHostState(h.Name, "unreachable", now)
		// Issue #94: the occupancy/VRAM data on this host's device rows is
		// now suspect — flag them probe-stale so admission stops trusting
		// their foreign_work verdicts (and the api surfaces them).
		_ = s.st.MarkDevicesProbeStale(id, now)
		return fmt.Errorf("scheduler: RegisterHost(%s): probe: %w", h.Name, err)
	}
	for _, r := range inv.Devices {
		vramTotal := r.VRAMTotalMB
		vramFree := r.VRAMFreeMB
		foreign := r.ForeignPIDs
		foreignOcc := len(foreign) > 0
		pidSummary := foreignPidSummary(foreign)
		// Brief O capability auto-tags: arch:<x> / runtime:<rt> /
		// model:<slug> are probe-owned metadata written alongside the
		// operator tags (operator tags survive every re-probe; stale
		// auto-tags are replaced). They make `jobd devices` queryable
		// by capability and let arch requirements match on the
		// probe-reported GFX Version even for models absent from the
		// scheduler's fallback table.
		dev := store.Device{
			HostID:             id,
			DeviceKey:          r.Key,
			Kind:               "gpu",
			Model:              r.Model,
			Runtime:            r.Runtime,
			VRAMTotalMB:        vramTotal,
			VRAMFreeMB:         vramFree,
			State:              "ok",
			LastSeenPidSummary: pidSummary,
			ForeignOccupied:    foreignOcc,
		}
		if auto := autoDeviceTags(dev, r.Arch); len(auto) > 0 {
			var stored []string
			var modelChanged bool
			if existing, derr := s.st.ListDevices(); derr == nil {
				for _, e := range existing {
					if e.HostID == id && e.DeviceKey == r.Key {
						stored = e.Tags
						// Issue #11: a model change means the slot swapped
						// hardware (reboot renumbered borg after its R9700
						// vanished). Capability-implying operator tags from
						// the old card are purged inside mergeAutoTags.
						modelChanged = e.Model != "" &&
							!strings.EqualFold(e.Model, r.Model)
						break
					}
				}
			}
			dev.Tags = mergeAutoTags(stored, dev, r.Arch, modelChanged)
		}
		if _, err := s.st.UpsertDevice(dev); err != nil {
			return fmt.Errorf("scheduler: RegisterHost(%s): device %s: %w", h.Name, r.Key, err)
		}
		// Persist the probe outcome explicitly: UpsertDevice never writes
		// NULLs over config, but the probe result is the authority on
		// foreign_occupied for this device (audit fix #4).
		// SetDeviceProbe additionally stamps device.last_probe_at=now and
		// pulls the row back to state='ok' after a probe-failure stale
		// mark (issue #94).
		//
		// Issue #9 follow-up: stamp on EVERY probe outcome, not only when
		// the occupancy query answered. A nil verdict (GPU tool hung ->
		// issue #9 sentinel) used to skip the stamp entirely, so a host
		// with a permanently-hung --showpids kept day-old VRAM values
		// while everything downstream believed "the probe is fresh" via
		// the HOST stamp — the #7 submit ceiling abstained and impossible
		// specs (1024MB on a 512MB iGPU, job 1026) sailed into the queue.
		// Known verdict: stamp the fresh free reading. Unknown verdict:
		// advance the age with vramFreeMB=nil (COALESCE keeps the last
		// reading) so freshness is truthful and gates abstain on the
		// OTHER axis they already check (nil verdict => not idleObserved).
		if foreign != nil {
			if err := s.st.MarkDeviceForeign(qualifiedExtID(h.Name, r.Key),
				foreignOcc, pidSummary, now); err != nil {
				return fmt.Errorf("scheduler: RegisterHost(%s): foreign %s: %w", h.Name, r.Key, err)
			}
			if err := s.st.SetDeviceProbe(qualifiedExtID(h.Name, r.Key),
				vramFree, pidSummary, now); err != nil {
				return fmt.Errorf("scheduler: RegisterHost(%s): probe stamp %s: %w", h.Name, r.Key, err)
			}
		} else {
			// Unknown occupancy: age advances (truthful freshness), the
			// stored VRAM/verdict stand, and occupancy_unknown=1 marks
			// the tri-state for the admission gates.
			if err := s.st.SetDeviceProbeUnknown(qualifiedExtID(h.Name, r.Key), now); err != nil {
				return fmt.Errorf("scheduler: RegisterHost(%s): probe stamp %s: %w", h.Name, r.Key, err)
			}
		}
	}
	cpuCores := int64(inv.CPUCores)
	memTotal := inv.MemTotalMB
	if _, err := s.st.UpsertDevice(store.Device{
		HostID:     id,
		DeviceKey:  "cpu",
		Kind:       "cpu_pool",
		CPUCores:   &cpuCores,
		MemTotalMB: &memTotal,
		State:      "ok",
	}); err != nil {
		return fmt.Errorf("scheduler: RegisterHost(%s): cpu_pool: %w", h.Name, err)
	}
	if err := s.st.SetHostState(h.Name, "up", now); err != nil {
		return err
	}
	// Brief T: persist the probe's 1-minute load so the lease-activity
	// sweep has cpu_pool usage evidence. inv.Load1 < 0 (host did not
	// report one) clears the stored stamp.
	if err := s.st.SetHostLoad(h.Name, inv.Load1, now); err != nil {
		return fmt.Errorf("scheduler: RegisterHost(%s): host load: %w", h.Name, err)
	}
	// probe_result audit (brief C finding #2): one event per successful
	// probe on the host entity, carrying the inventory size and how many
	// foreign compute processes the probe saw (per-device + host-wide
	// unattributed).
	foreignCount := len(inv.HostForeign)
	for _, r := range inv.Devices {
		foreignCount += len(r.ForeignPIDs)
	}
	hostRow, err := s.st.GetHost(h.Name)
	if err != nil || hostRow == nil {
		return fmt.Errorf("scheduler: RegisterHost(%s): host read-back: %w", h.Name, err)
	}
	s.logEvent(store.Event{
		Ts: now, Actor: "scheduler", Type: "probe_result",
		EntityType: "host", EntityID: hostRow.ID,
		Detail: map[string]any{
			"devices": len(inv.Devices),
			"foreign": foreignCount,
		},
	})
	return nil
}

// qualifiedExtID composes the store's device ext_id ("host:key") from the
// host name and the probe-reported device key.
func qualifiedExtID(hostName, key string) string {
	return hostName + ":" + key
}

// foreignPidSummary renders foreign processes as the compact one-line
// summary the store keeps per device, e.g.
//
//	"pid 4123 test-kvq-fidelity 28100MB"
//
// Multiple processes join with "; ". VRAM is omitted when unknown (0).
func foreignPidSummary(procs []transport.ForeignProcess) string {
	parts := make([]string, 0, len(procs))
	for _, p := range procs {
		if p.VRAMMB > 0 {
			parts = append(parts, fmt.Sprintf("pid %d %s %dMB", p.PID, p.Name, p.VRAMMB))
		} else {
			parts = append(parts, fmt.Sprintf("pid %d %s", p.PID, p.Name))
		}
	}
	return strings.Join(parts, "; ")
}

// fleet is the point-in-time placement view: devices grouped by host with
// occupancy from admitted/running jobs and active held leases.
type fleet struct {
	hosts  []store.Host
	byHost map[int64][]store.Device // host id -> gpu devices (store order)
	// allHosts is the registry-wide host list (EVERY state, sorted by id)
	// and allGpus every gpu row. The static unsatisfiability check (brief
	// N) runs over them, not over hosts/byHost: host state, fences,
	// leases, occupancy and live VRAM are all removable/dynamic inputs —
	// only the stored requirement-vs-label shape decides "can never
	// match".
	allHosts []store.Host
	allGpus  []store.Device
	fenced   map[string]bool // ext_id -> fenced (unexpired fence or flag)
	// foreign maps ext_id -> probe-reported foreign pid summary for
	// devices currently occupied by compute the broker does not manage.
	foreign map[string]string
	jobUse  map[string]int  // ext_id -> admitted+running job count
	lease   map[string]bool // ext_id -> under an active held lease
	// now is the admission tick; staleS is Options.StaleProbeS. A foreign
	// verdict is only trusted as foreign_work while the device's probe age
	// is within the threshold (issue #94); older data refuses as
	// probe_stale.
	now    int64
	staleS int64
}

func (s *Scheduler) loadFleet(now int64) (*fleet, error) {
	f := &fleet{
		byHost:  make(map[int64][]store.Device),
		fenced:  make(map[string]bool),
		foreign: make(map[string]string),
		jobUse:  make(map[string]int),
		lease:   make(map[string]bool),
		now:     now,
		staleS:  int64(s.opt.StaleProbeS),
	}
	hosts, err := s.st.ListHosts()
	if err != nil {
		return nil, fmt.Errorf("scheduler: ListHosts: %w", err)
	}
	f.allHosts = hosts
	sort.Slice(f.allHosts, func(i, j int) bool { return f.allHosts[i].ID < f.allHosts[j].ID })
	for _, h := range hosts {
		if h.State == "up" {
			f.hosts = append(f.hosts, h)
		}
	}
	sort.Slice(f.hosts, func(i, j int) bool { return f.hosts[i].ID < f.hosts[j].ID })

	devices, err := s.st.ListDevices()
	if err != nil {
		return nil, fmt.Errorf("scheduler: ListDevices: %w", err)
	}
	for _, d := range devices {
		if d.Kind == "gpu" {
			f.allGpus = append(f.allGpus, d)
			f.byHost[d.HostID] = append(f.byHost[d.HostID], d)
		}
		if d.Fenced {
			f.fenced[d.ExtID] = true
		}
		if d.ForeignOccupied {
			f.foreign[d.ExtID] = d.LastSeenPidSummary
		}
	}
	fences, err := s.st.ActiveFences()
	if err != nil {
		return nil, fmt.Errorf("scheduler: ActiveFences: %w", err)
	}
	for _, fence := range fences {
		// Belt-and-braces until check (audit fix #3): a timed fence whose
		// until is in the past no longer blocks even if the ExpireFences
		// sweep has not ticked yet this cycle.
		if fence.Until != nil && *fence.Until < now {
			continue
		}
		for _, ext := range fence.DeviceIDs {
			f.fenced[ext] = true
		}
	}
	leases, err := s.st.ActiveLeases()
	if err != nil {
		return nil, fmt.Errorf("scheduler: ActiveLeases: %w", err)
	}
	for _, l := range leases {
		for _, ext := range l.DeviceIDs {
			f.lease[ext] = true
		}
	}
	// Occupancy from live job placements (point-in-time accounting).
	for _, state := range []string{"admitted", "running"} {
		jobs, err := s.st.ListJobs(state, "")
		if err != nil {
			return nil, fmt.Errorf("scheduler: ListJobs(%s): %w", state, err)
		}
		for _, j := range jobs {
			for _, ext := range j.DeviceIDs {
				f.jobUse[ext]++
			}
		}
	}
	return f, nil
}

// probeFresh reports whether the device's latest occupancy verdict is
// trustworthy for a foreign_work refusal (issue #94): the row says 'ok',
// it carries a probe stamp, and that stamp is within the StaleProbeS
// threshold of this admission tick.
func (f *fleet) probeFresh(d store.Device) bool {
	return d.State == "ok" && d.LastProbeAt != nil &&
		f.now-*d.LastProbeAt <= f.staleS
}

// jobForeignPolicy resolves the foreign-occupancy policy (migration 007
// contract): the explicit Job.ForeignPolicy wins; an empty value falls back
// to the legacy Requirements.AllowForeign mapping (true -> ignore,
// false/absent -> block) so in-memory or pre-007 job shapes behave exactly
// as before.
func jobForeignPolicy(j *store.Job) string {
	switch j.ForeignPolicy {
	case "block", "fit", "ignore":
		return j.ForeignPolicy
	}
	if j.Req.AllowForeign {
		return "ignore"
	}
	return "block"
}

// jobFitMargin returns the fit-policy safety margin: the job's
// FitMarginMB, or the documented 2048 MB default when unset.
func jobFitMargin(j *store.Job) int64 {
	if j.FitMarginMB > 0 {
		return j.FitMarginMB
	}
	return 2048
}

// fitFreeOK reports the pure VRAM headroom test of policy=fit (contract):
// the live free reading exists and free - margin >= vram_each_mb. Probe
// freshness is checked separately (stale verdicts refuse as probe_stale).
func fitFreeOK(d store.Device, j *store.Job) bool {
	return d.VRAMFreeMB != nil &&
		*d.VRAMFreeMB-jobFitMargin(j) >= j.Req.VRAMEachMB
}

// fitAccepts is the full policy=fit admission test for one foreign-occupied
// device: fresh probe verdict plus the live-free-minus-margin headroom.
// CPU pools never carry foreign verdicts, so this only gates GPU placement.
func (f *fleet) fitAccepts(d store.Device, j *store.Job) bool {
	return f.probeFresh(d) && fitFreeOK(d, j)
}

// runtimeMatch reports whether device d satisfies the job's runtime
// requirement (brief M): ” matches any device; otherwise the device's
// probe-reported Runtime (cuda|rocm|none) must equal the requested value
// exactly, so a cuda job is never placed on a rocm card.
func runtimeMatch(d store.Device, j *store.Job) bool {
	return j.Req.Runtime == "" || d.Runtime == j.Req.Runtime
}

// placeable reports whether device d can take another job right now for
// job j: not fenced, not leased, below max_concurrent, matching the job's
// capability requirements (runtime + model + arch; brief O), and allowed
// by the job's foreign_policy (block:
// fresh foreign occupancy refuses; fit: the card may host despite foreign
// occupancy with a fresh probe and enough live free minus the margin;
// ignore: no foreign check at all).
func (f *fleet) placeable(d store.Device, j *store.Job) bool {
	if !capabilityMatch(d, j) {
		return false
	}
	if f.fenced[d.ExtID] {
		return false
	}
	if f.lease[d.ExtID] {
		return false
	}
	if _, occ := f.foreign[d.ExtID]; occ {
		switch jobForeignPolicy(j) {
		case "ignore":
			// foreign check skipped entirely
		case "fit":
			if !f.fitAccepts(d, j) {
				return false
			}
		default: // block
			return false
		}
	}
	return f.jobUse[d.ExtID] < d.MaxConcurrent
}

// hostDeviceTagsMatch reports whether device d on host h satisfies the
// job's tag requirements. The match universe is the union of the host's
// labels and the device's labels (operator labels plus the probe-owned
// arch:/runtime:/model: auto-tags): host tags are fleet-wide labels set at
// registration, device labels are set via `jobd device config --tags`.
// The dynamic admission gate matches on this union so it agrees with the
// static (brief N) filter — which uses the same host+device universe.
// Gating on host tags ALONE was the misadmission the watcher caught on
// 2026-12-17: a free, tag-matching card was rejected at the host gate and
// the job starved behind a no_fit refusal.
func hostDeviceTagsMatch(h store.Host, d store.Device, want []string) bool {
	return tagsSubset(want, unionTags(h.Tags, d.Tags))
}

// fitOutcome is the result of a placement search for one job.
type fitOutcome struct {
	hostID    int64
	devices   []string
	placeable bool
	// diagnostics for reason classification:
	sawFenced     bool // viable-by-VRAM device exists but is fenced
	sawLeased     bool // viable-by-VRAM device exists but is leased/at max_concurrent
	// leasedExt names the FIRST sawLeased device (issue #10): the actual
	// slot/lease conflict, which on a mixed fleet is often not the
	// largest-VRAM candidate the generic bestExt tracks.
	leasedExt string
	sawForeign    bool // viable-by-VRAM device exists but has FRESH foreign occupancy
	sawProbeStale bool // viable-by-VRAM device exists with foreign occupancy whose probe data is stale/unknown (issue #94)
	sawForeignFit bool // policy=fit: viable device has FRESH foreign occupancy but free minus margin is short
	// foreignDetail carries the pid summary of the first foreign-blocked
	// candidate so the refusal detail renders real probe data.
	foreignDetail string
	// probeStaleExt/probeStaleSum/probeStaleAge describe the first
	// stale-occupied candidate for the probe_stale refusal detail.
	probeStaleExt  string
	probeStaleSum  string
	probeStaleAgeS int64
	// foreignFitExt/foreignFitSum/foreignFitFree describe the first
	// fit-policy candidate whose live free minus margin was insufficient
	// (migration 007 foreign_fit refusal detail).
	foreignFitExt  string
	foreignFitSum  string
	foreignFitFree int64
	// runtimeMismatchExt/runtimeMismatchRuntime describe the first
	// VRAM-viable device rejected because its probe runtime differs from
	// the job's requirements.runtime (brief M runtime_mismatch detail).
	sawRuntimeMismatch bool
	runtimeMismatchExt string
	runtimeMismatchRun string
	// capabilityMismatchExt/capabilityMismatchDetail describe the first
	// VRAM-viable device rejected because its MODEL or ARCH differs from
	// the job's requirements.model / requirements.arch (brief O
	// capability_mismatch detail; the detail names the device's actual
	// model/derived arch vs what was requested).
	sawCapabilityMismatch bool
	capabilityMismatchExt string
	// capabilityMismatchDetail names the dimension, device value, and
	// requested value, e.g. `model "Tesla PG500-216" does not contain
	// "3090"` or `arch sm_86 (derived), job requires sm_70`.
	capabilityMismatchDetail string
}

// fit searches the fleet for gpus free devices satisfying the job. A nil
// result with diagnostics yields a stable refusal reason.
func (f *fleet) fit(j *store.Job) fitOutcome {
	var out fitOutcome
	need := j.Req.GPUs
	if need <= 0 {
		need = 0
	}
	if need == 0 {
		// CPU-only jobs are not placed on gpu devices; admit on the first
		// up host without device placement (v1 scope: gpu queue).
		for _, h := range f.hosts {
			if j.Req.HostPin == "" || j.Req.HostPin == h.Name {
				out.hostID = h.ID
				out.placeable = true
				return out
			}
		}
		out.sawLeased = len(f.hosts) > 0
		return out
	}
	for _, h := range f.hosts {
		if j.Req.HostPin != "" && j.Req.HostPin != h.Name {
			continue
		}
		var freeForJob []string
		for _, d := range f.byHost[h.ID] {
			// Tag gate on the host+device union (host labels are
			// fleet-wide; device labels include the operator tags and
			// the arch:/runtime:/model: auto-tags). A host whose labels
			// alone miss the requirement is NOT skipped: a tag-matching
			// card on that host is still a valid landing spot (the
			// host-only gate starved the 2026-12-17 misadmission).
			if !hostDeviceTagsMatch(h, d, j.Req.Tags) {
				continue
			}
			vramOK := d.VRAMFreeMB == nil || *d.VRAMFreeMB >= j.Req.VRAMEachMB
			if !vramOK {
				continue
			}
			// Capability gate (brief M + O): a VRAM-viable card whose
			// probe runtime, model substring, or derived arch differs
			// from the job's requirements can never run this job —
			// classify and skip before the other reasons so a rocm
			// card never shows up as a fenced/foreign cuda candidate,
			// and an sm_70 card never masks capacity behind a
			// no_fit for an sm_86-pinned job.
			if verdict := capabilityVerdict(d, j); verdict != "" {
				if verdict == "runtime" {
					out.sawRuntimeMismatch = true
					if out.runtimeMismatchExt == "" {
						out.runtimeMismatchExt = d.ExtID
						out.runtimeMismatchRun = d.Runtime
					}
				} else {
					out.sawCapabilityMismatch = true
					if out.capabilityMismatchExt == "" {
						out.capabilityMismatchExt = d.ExtID
						out.capabilityMismatchDetail = capabilityMismatchText(d, j, verdict)
					}
				}
				continue
			}
			// Viable by VRAM: classify why it is not placeable.
			foreignSum, isForeign := f.foreign[d.ExtID]
			policy := jobForeignPolicy(j)
			switch {
			case f.fenced[d.ExtID]:
				out.sawFenced = true
			case isForeign && policy == "block" && f.probeFresh(d):
				out.sawForeign = true
				if out.foreignDetail == "" {
					if foreignSum != "" {
						out.foreignDetail = foreignSum
					} else {
						out.foreignDetail = d.ExtID
					}
				}
			case isForeign && policy == "block":
				// Occupied but the data is stale/unknown: still refused
				// (fail-safe), labeled probe_stale with its age (issue #94).
				out.sawProbeStale = true
				if out.probeStaleExt == "" {
					out.probeStaleExt = d.ExtID
					out.probeStaleSum = foreignSum
					if d.LastProbeAt != nil {
						out.probeStaleAgeS = f.now - *d.LastProbeAt
					} else {
						out.probeStaleAgeS = -1 // never stamped
					}
				}
			case isForeign && policy == "fit" && !f.probeFresh(d):
				// Fit still refuses fail-safe on stale/unknown occupancy
				// data — probe_stale semantics unchanged (contract).
				out.sawProbeStale = true
				if out.probeStaleExt == "" {
					out.probeStaleExt = d.ExtID
					out.probeStaleSum = foreignSum
					if d.LastProbeAt != nil {
						out.probeStaleAgeS = f.now - *d.LastProbeAt
					} else {
						out.probeStaleAgeS = -1 // never stamped
					}
				}
			case isForeign && policy == "fit" && !fitFreeOK(d, j):
				// Fresh verdict, but live free minus the margin is short:
				// the foreign_fit refusal (contract detail template).
				out.sawForeignFit = true
				if out.foreignFitExt == "" {
					out.foreignFitExt = d.ExtID
					out.foreignFitSum = foreignSum
					if d.VRAMFreeMB != nil {
						out.foreignFitFree = *d.VRAMFreeMB
					}
				}
			case f.lease[d.ExtID] || f.jobUse[d.ExtID] >= d.MaxConcurrent:
				out.sawLeased = true
				if out.leasedExt == "" {
					out.leasedExt = d.ExtID
				}
			default:
				freeForJob = append(freeForJob, d.ExtID)
			}
			if len(freeForJob) >= need {
				out.hostID = h.ID
				out.devices = freeForJob[:need]
				out.placeable = true
				return out
			}
		}
	}
	return out
}

// estSeconds returns the job's estimated duration: EstDurationS, else the
// median duration sample for its signature, else 3600.
func (s *Scheduler) estSeconds(j *store.Job) int64 {
	if j.EstDurationS != nil {
		return *j.EstDurationS
	}
	if j.Signature != "" {
		if med, err := s.st.DurationMedian(j.Signature); err == nil && med != nil {
			return int64(*med)
		}
	}
	return 3600
}

// recordDecision emits a store_decision event for job id with a reason.
func (s *Scheduler) recordDecision(now int64, jobID int64, reason string) {
	s.logEvent(store.Event{
		Ts:         now,
		Actor:      "scheduler",
		Type:       "store_decision",
		EntityType: "job",
		EntityID:   jobID,
		Detail:     map[string]any{"reason": reason},
	})
}

// AdmitOnce walks every queue in FIFO order, admitting jobs that fit. A job
// that cannot fit becomes the queue's blocker; later jobs backfill past it
// only when they fit and their estimate finishes before the blocker's
// projected start. Returns the admitted job ids.
func (s *Scheduler) AdmitOnce(ctx context.Context, now int64) ([]int64, error) {
	queues, err := s.queuedQueues()
	if err != nil {
		return nil, err
	}
	f, err := s.loadFleet(now)
	if err != nil {
		return nil, err
	}

	var admitted []int64
	for _, q := range queues {
		jobs, err := s.st.QueueFront(q)
		if err != nil {
			return nil, fmt.Errorf("scheduler: QueueFront(%q): %w", q, err)
		}
		blockerRemaining := (*int64)(nil) // est remaining of first fit-blocked job
		for i := range jobs {
			j := &jobs[i]

			// Gate checks (hold position; never become blockers).
			if j.NotBefore != nil && now < *j.NotBefore {
				s.refuse(now, j.ID, "not_before", gateDetailNotBefore(j, now))
				continue
			}
			if ok, err := s.dependenciesMet(j); err != nil {
				return nil, err
			} else if !ok {
				dep, derr := s.st.GetJob(*j.DependsOn)
				depState := "unknown"
				if derr == nil && dep != nil {
					depState = dep.State
				}
				s.refuse(now, j.ID, "depends_on", gateDetailDependsOn(j, depState))
				continue
			}

			// Static-unsatisfiability filter (brief N): a job whose
			// requirements can never match ANY device in the registry
			// (e.g. tags=["cuda"] when no label universe contains it)
			// refuses as 'unsatisfiable' and, exactly like the fence
			// precedent, registers NO backfill blocker — later jobs flow
			// around it instead of starving behind an impossible head.
			if detail, bad := f.staticUnsat(j); bad {
				s.refuse(now, j.ID, reasonUnsatisfiable, detail)
				continue
			}

			// Queue-front jobs declaring may_preempt_tags resolve
			// lease conflicts first ("3am model swap"): holds their
			// tags can touch are revoked (audited), untouchable
			// holds refuse the job as blocked_by_lease.
			if i == 0 && len(j.MayPreemptTags) > 0 {
				blocked, perr := s.preemptFrontLeases(f, j, now)
				if perr != nil {
					return nil, perr
				}
				if blocked {
					s.refuse(now, j.ID, "blocked_by_lease", s.leaseRefusalDetail(j))
					if blockerRemaining == nil {
						rem := s.estSeconds(j)
						blockerRemaining = &rem
					}
					continue
				}
			}

			out := f.fit(j)
			if !out.placeable {
				reason := "no_fit"
				switch {
				case out.sawFenced:
					reason = "fenced"
				case out.sawForeign:
					reason = "foreign_work"
				case out.sawProbeStale:
					reason = "probe_stale"
				case out.sawForeignFit:
					reason = "foreign_fit"
				case out.sawLeased:
					reason = "blocked_by_lease"
				case out.sawRuntimeMismatch:
					// Every VRAM-viable card runs a different GPU
					// runtime than the job requires (brief M). Last
					// in the precedence: a transient hold (fence,
					// lease, foreign work) on a runtime-capable card
					// is the more actionable answer when both exist.
					reason = "runtime_mismatch"
				case out.sawCapabilityMismatch:
					// Every VRAM-viable card fails the job's
					// model/arch capability requirement (brief O).
					// Same precedence logic as runtime_mismatch —
					// a transient hold on a capable card wins.
					reason = "capability_mismatch"
				}
				detail := s.fitRefusalDetail(f, j, out, reason)
				if reason == "blocked_by_lease" && len(j.MayPreemptTags) > 0 {
					detail = s.leaseRefusalDetail(j)
				}
				s.refuse(now, j.ID, reason, detail)
				// A fence is an administrative hold with no projected
				// start; it holds the line but does not suppress
				// backfill. Foreign occupancy is the same kind of
				// open-ended external hold, and so is a stale-unknown
				// occupancy verdict (issue #94: probe_stale behaves like
				// foreign_work, never a capacity blocker). A foreign_fit
				// refusal is foreign occupancy too — the card capacity
				// itself is what a no_fit would report (contract). A
				// A runtime_mismatch (brief M) or a
				// capability_mismatch (brief O) is a permanent
				// hardware exclusion with no projected
				// resolution time either — it must never become
				// a capacity blocker.
				if blockerRemaining == nil && reason != "fenced" &&
					reason != "foreign_work" && reason != "probe_stale" &&
					reason != "foreign_fit" && reason != "runtime_mismatch" &&
					reason != "capability_mismatch" {
					rem := s.estSeconds(j)
					blockerRemaining = &rem
				}
				continue
			}

			// Backfill guard: past a blocked head, admit only if this job
			// finishes before the blocker's projected start.
			if blockerRemaining != nil {
				est := s.estSeconds(j)
				if !s.opt.Backfill || est >= *blockerRemaining {
					s.refuse(now, j.ID, "no_fit", backfillDetail(est, *blockerRemaining))
					continue
				}
			}

			s.admitWithFleet(j, out, now, f, &admitted)
		}
	}
	return admitted, nil
}

// admitWithFleet admits j and updates the fleet occupancy in place.
func (s *Scheduler) admitWithFleet(j *store.Job, out fitOutcome, now int64, f *fleet, admitted *[]int64) {
	if err := s.admitJob(j, out, now); err != nil {
		return
	}
	for _, ext := range out.devices {
		f.jobUse[ext]++
	}
	*admitted = append(*admitted, j.ID)
}

// queuedQueues returns the distinct queue names holding queued jobs.
func (s *Scheduler) queuedQueues() ([]string, error) {
	jobs, err := s.st.ListJobs("queued", "")
	if err != nil {
		return nil, fmt.Errorf("scheduler: ListJobs(queued): %w", err)
	}
	seen := make(map[string]bool)
	var out []string
	for _, j := range jobs {
		if !seen[j.Queue] {
			seen[j.Queue] = true
			out = append(out, j.Queue)
		}
	}
	sort.Strings(out)
	return out, nil
}

// terminalStates is the set of job states that satisfy depends_on.
var terminalStates = map[string]bool{
	"done": true, "failed": true, "canceled": true, "preempted": true, "timed_out": true,
}

// dependenciesMet reports whether every depends_on target of j has reached
// a terminal state.
func (s *Scheduler) dependenciesMet(j *store.Job) (bool, error) {
	if j.DependsOn == nil {
		return true, nil
	}
	dep, err := s.st.GetJob(*j.DependsOn)
	if err != nil {
		return false, fmt.Errorf("scheduler: dependency %d of job %d: %w", *j.DependsOn, j.ID, err)
	}
	return terminalStates[dep.State], nil
}

// admitJob transitions queued->admitted with host/device/log mutators and
// emits job_admitted + store_decision events. The transport launch happens
// later in PollOnce, strictly after this transition commits.
func (s *Scheduler) admitJob(j *store.Job, out fitOutcome, now int64) error {
	hostID := out.hostID
	deviceIDs := out.devices
	logPath := logPathFor(j.ID)
	err := s.st.TransitionJob(j.ID, "queued", "admitted", now,
		func(m *store.Job) {
			m.HostID = &hostID
			m.DeviceIDs = deviceIDs
			m.LogPath = logPath
		})
	if err != nil {
		return fmt.Errorf("scheduler: admit job %d: %w", j.ID, err)
	}
	// Fresh refusal-dedup slate (brief N): if this job is ever re-queued,
	// its next refusal records an event even if it repeats an old reason.
	delete(s.lastRefusal, j.ID)
	s.logEvent(store.Event{
		Ts: now, Actor: "scheduler", Type: "job_admitted",
		EntityType: "job", EntityID: j.ID,
		Detail: map[string]any{"host_id": hostID, "devices": deviceIDs},
	})
	s.recordDecision(now, j.ID, "admitted")
	return nil
}

// hostRefByID maps host ids to transport refs from the current fleet.
func (s *Scheduler) hostRefByID() (map[int64]transport.HostRef, error) {
	hosts, err := s.st.ListHosts()
	if err != nil {
		return nil, fmt.Errorf("scheduler: ListHosts: %w", err)
	}
	out := make(map[int64]transport.HostRef, len(hosts))
	for _, h := range hosts {
		out[h.ID] = transport.HostRef{Name: h.Name, SSHTarget: h.SSHTarget, Port: h.SSHPort}
	}
	return out, nil
}

// PollOnce advances the lifecycle: launches admitted jobs (transport launch
// strictly after the queued->admitted commit in AdmitOnce), polls running
// jobs to a terminal state, and records duration samples.
func (s *Scheduler) PollOnce(ctx context.Context, now int64) error {
	refs, err := s.hostRefByID()
	if err != nil {
		return err
	}

	// Watchdog sweep: TTL-breached leases expire before this tick's polls,
	// freeing their devices for the next admission pass.
	if err := s.leaseExpirySweep(now); err != nil {
		return fmt.Errorf("scheduler: lease expiry sweep: %w", err)
	}

	// Orphan-cleanup sweep: grace-expired group TERM escalations fire
	// KILL (opt-in jobs only; see orphan.go).
	s.escalateGroupKills(ctx, now)

	// Fence sweep: timed fences (until < now) auto-clear (with a
	// fence_cleared audit event) next to the lease sweep, so ActiveFences
	// stays truthful for admission and the api layer (audit fix #3).
	if _, err := s.st.ExpireFences(now); err != nil {
		return fmt.Errorf("scheduler: fence expiry sweep: %w", err)
	}

	// Launch admitted jobs: admitted -> running with pid + started_at.
	pending, err := s.st.ListJobs("admitted", "")
	if err != nil {
		return fmt.Errorf("scheduler: ListJobs(admitted): %w", err)
	}
	for i := range pending {
		j := &pending[i]
		ref, ok := refs[*j.HostID]
		if !ok {
			return fmt.Errorf("scheduler: launch job %d: host %d unknown", j.ID, *j.HostID)
		}
		// POSIX-quote every argv element before joining (incident job
		// 326): a plain strings.Join truncated `bash -lc '<multi-word
		// script>'` to `bash -lc echo ...` on the remote re-parse.
		// See shellquote.go.
		cmd := shellJoin(j.Command)
		pid, err := s.tp.Launch(ctx, ref, cmd, j.LogPath)
		if err != nil {
			return fmt.Errorf("scheduler: launch job %d on %s: %w", j.ID, ref.Name, err)
		}
		startedAt := now
		err = s.st.TransitionJob(j.ID, "admitted", "running", now,
			func(m *store.Job) {
				m.RemotePID = &pid
				m.StartedAt = &startedAt
			})
		if err != nil {
			return fmt.Errorf("scheduler: running transition job %d: %w", j.ID, err)
		}
		s.logEvent(store.Event{
			Ts: now, Actor: "scheduler", Type: "job_started",
			EntityType: "job", EntityID: j.ID,
			Detail: map[string]any{"pid": pid, "host": ref.Name},
		})
	}

	// Poll running jobs: exited -> done/failed + sample; gone -> failed.
	running, err := s.st.ListJobs("running", "")
	if err != nil {
		return fmt.Errorf("scheduler: ListJobs(running): %w", err)
	}
	for i := range running {
		j := &running[i]
		if j.RemotePID == nil || j.HostID == nil {
			continue
		}
		ref, ok := refs[*j.HostID]
		if !ok {
			// One dead host must not stall the fleet: log and advance the
			// other jobs (audit fix #7).
			fmt.Fprintf(os.Stderr, "jobd: poll job %d: host %d unknown\n", j.ID, *j.HostID)
			continue
		}
		// Watchdog state machine first: it may settle the job (grace KILL)
		// or mark it as under escalation so an observed death settles to
		// timed_out instead of done/failed/canceled.
		wdActive, wdSettled := s.runWatchdog(ctx, j, now, refs)
		if wdSettled {
			continue
		}
		donePath := j.LogPath + ".done"
		rt, err := s.tp.Poll(ctx, ref, *j.RemotePID, donePath)
		if err != nil {
			// A host that fails to answer this poll must not abort the
			// tick: other jobs on other hosts still advance (audit fix #7).
			fmt.Fprintf(os.Stderr, "jobd: poll job %d: %v\n", j.ID, err)
			continue
		}
		switch rt.Status {
		case "exited":
			// A watchdog-escalated process that died to TERM/KILL is a
			// timeout, not a completion; no duration sample (the run was
			// truncated, it would poison the ETA median).
			if wdActive {
				p, _ := s.takePending(j.ID)
				if err := s.settleWatchdog(j, now, p.reason); err != nil {
					return err
				}
				continue
			}
			code := 0
			if rt.ExitCode != nil {
				code = *rt.ExitCode
			}
			to := "done"
			if code != 0 {
				to = "failed"
			}
			// A user cancel settled the process; state it canceled, not
			// done/failed.
			if s.isCanceling(j.ID) {
				to = "canceled"
			}
			endedAt := now
			err := s.st.TransitionJob(j.ID, "running", to, now,
				func(m *store.Job) {
					m.ExitCode = &code
					m.EndedAt = &endedAt
				})
			if err != nil {
				return fmt.Errorf("scheduler: %s transition job %d: %w", to, j.ID, err)
			}
			evtType := "job_ended"
			if to == "canceled" {
				evtType = "job_canceled"
			}
			s.logEvent(store.Event{
				Ts: now, Actor: "scheduler", Type: evtType,
				EntityType: "job", EntityID: j.ID,
				Detail: map[string]any{"state": to, "exit_code": code},
			})
			s.recordSample(j, now)
			// Opt-in orphan cleanup fires only after the durable
			// transition. A user-cancel settled job is excluded: the
			// Cancel flow already TERM/KILLs the whole tree via
			// transport.Signal, and double-cleaning races it.
			if to != "canceled" {
				s.startGroupCleanup(ctx, now, j, ref)
			}
		case "gone":
			if wdActive {
				p, _ := s.takePending(j.ID)
				if err := s.settleWatchdog(j, now, p.reason); err != nil {
					return err
				}
				continue
			}
			to := "failed"
			if s.isCanceling(j.ID) {
				to = "canceled"
			}
			err := s.st.TransitionJob(j.ID, "running", to, now)
			if err != nil {
				return fmt.Errorf("scheduler: %s transition job %d: %w", to, j.ID, err)
			}
			reason := "orphaned"
			evtType := "job_failed"
			if to == "canceled" {
				reason = "canceled"
				evtType = "job_canceled"
			}
			s.logEvent(store.Event{
				Ts: now, Actor: "scheduler", Type: evtType,
				EntityType: "job", EntityID: j.ID,
				Detail: map[string]any{"reason": reason},
			})
			// No group cleanup on the 'gone' path, even for opted-in
			// jobs: the wrapper died WITHOUT its done marker (broker
			// down mid-launch, OOM-killed shell), so the group's state
			// is unknown — children may have never started or may be
			// legitimately mid-init under a reparented session.
			// Orphan evidence (marker present) is what licenses the
			// sweep; ambiguous evidence kills nothing (brief I §3).
		case "running":
			// untouched
		}
	}
	return nil
}

// recordSample records a duration sample for a finished job:
// duration = ended - started (job signature only, skipped when empty).
func (s *Scheduler) recordSample(j *store.Job, now int64) {
	if j.Signature == "" {
		return
	}
	start := now
	if j.StartedAt != nil {
		start = *j.StartedAt
	}
	dur := now - start
	if dur < 0 {
		dur = 0
	}
	_ = s.st.AddDurationSample(j.Signature, dur, j.ID, now)
}
