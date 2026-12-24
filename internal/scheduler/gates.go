package scheduler

// gates.go implements leaf 03-scheduler/02-gates-eta.md on top of the
// 01-core admission walk: the refusal surface (stable reason + concrete
// store-derived detail), interruptible-lease preemption for queue-front
// jobs declaring may_preempt_tags, and the Estimate projection.

import (
	"fmt"
	"time"

	"gpu-jobd/internal/store"
)

// ---------------------------------------------------------------- refusal surface

// refuse records a stable refusal reason plus its concrete detail for jobID
// and emits the store_decision event. Reasons are exactly the stable
// documented set; details carry device ids, MB numbers, lease holders, and
// pid summaries taken from store state (never literals).
//
// The why maps update on every call (the serve loop re-evaluates blocked
// jobs every tick and the `why` endpoint must stay fresh), but the
// store_decision event fires ONLY when the reason changes for that job
// (brief N): per-tick identical refusals produced 14k events on one job
// before the dedup.
func (s *Scheduler) refuse(now, jobID int64, reason, detail string) {
	s.why[jobID] = reason
	s.whyDetail[jobID] = detail
	if s.lastRefusal[jobID] == reason {
		return
	}
	s.lastRefusal[jobID] = reason
	s.recordDecision(now, jobID, reason)
}

// gateDetailNotBefore renders the not_before refusal detail.
func gateDetailNotBefore(j *store.Job, now int64) string {
	return fmt.Sprintf("not_before=%d is in the future (now=%d, opens in %ds)",
		*j.NotBefore, now, *j.NotBefore-now)
}

// gateDetailDependsOn renders the depends_on refusal detail.
func gateDetailDependsOn(j *store.Job, depState string) string {
	return fmt.Sprintf("depends_on job %d is %q (not terminal; terminal set: done|failed|canceled|preempted|timed_out)",
		*j.DependsOn, depState)
}

// backfillDetail renders the backfill-guard refusal detail.
func backfillDetail(est, blockerRemaining int64) string {
	return fmt.Sprintf("backfill guard: est %ds does not finish before the blocker's projected start (blocker est remaining %ds)",
		est, blockerRemaining)
}

// leaseRefusalDetail renders the blocked_by_lease detail for a may_preempt
// job facing a hold its tags cannot touch: which lease, whose, on what.
func (s *Scheduler) leaseRefusalDetail(j *store.Job) string {
	leases, err := s.st.ActiveLeases()
	if err != nil || len(leases) == 0 {
		return "blocked by an active lease"
	}
	for _, l := range leases {
		if !tagsIntersect(l.Tags, j.MayPreemptTags) {
			return fmt.Sprintf("may_preempt tags %v cannot touch lease %d (holder %s, tags %v) on %v",
				j.MayPreemptTags, l.ID, l.Holder, l.Tags, l.DeviceIDs)
		}
	}
	return fmt.Sprintf("blocked by %d active lease(s)", len(leases))
}

// fitRefusalDetail renders the why-not-scheduled detail for a fit-check
// refusal from live fleet state: the job's demand, the best VRAM-viable
// candidate device, its free MB, job slot usage, lease holder, and foreign
// pid summary - all read from the store, never hardcoded.
func (s *Scheduler) fitRefusalDetail(f *fleet, j *store.Job, out fitOutcome, reason string) string {
	need := j.Req.GPUs
	if need < 1 {
		need = 1
	}
	req := fmt.Sprintf("needs %d gpu(s)", need)
	if j.Req.VRAMEachMB > 0 {
		req += fmt.Sprintf(" with %dMB free each", j.Req.VRAMEachMB)
	}

	viable := 0
	bestExt, bestFree := "", int64(-1)
	var bestDev store.Device
	largestExt, largestFree := "", int64(-1)
	for _, h := range f.hosts {
		if j.Req.HostPin != "" && j.Req.HostPin != h.Name {
			continue
		}
		for _, d := range f.byHost[h.ID] {
			if !hostDeviceTagsMatch(h, d, j.Req.Tags) {
				continue
			}
			free := int64(-1)
			if d.VRAMFreeMB != nil {
				free = *d.VRAMFreeMB
			}
			if free > largestFree {
				largestFree, largestExt = free, d.ExtID
			}
			vramOK := d.VRAMFreeMB == nil || *d.VRAMFreeMB >= j.Req.VRAMEachMB
			if !vramOK {
				continue
			}
			viable++
			if free > bestFree {
				bestFree, bestExt, bestDev = free, d.ExtID, d
			}
		}
	}

	switch {
	case viable == 0:
		if largestExt == "" {
			return fmt.Sprintf("%s: no up host with gpu devices (host pin %q)", req, j.Req.HostPin)
		}
		return fmt.Sprintf("%s: no gpu has enough free vram (largest %s has %dMB)",
			req, largestExt, largestFree)
	case reason == "foreign_work":
		// Real probe data: the pid summary the store kept for the blocked
		// device (fit already recorded it on the outcome).
		sum := out.foreignDetail
		if sum == "" {
			sum = bestDev.LastSeenPidSummary
		}
		if sum == "" {
			return fmt.Sprintf("%s: only candidate %s (%dMB free) is occupied by foreign compute work",
				req, bestExt, bestFree)
		}
		return fmt.Sprintf("%s: only candidate %s (%dMB free) is occupied by foreign compute work (foreign pids: %s)",
			req, bestExt, bestFree, sum)
	case reason == "probe_stale":
		// Issue #94: occupied per the stored verdict, but the verdict's
		// probe data is stale/unknown — fail-safe refusal, explicitly
		// labeled with the age instead of a silent foreign_work block.
		return s.probeStaleDetail(req, out)
	case reason == "foreign_fit":
		// Migration 007 policy=fit: fresh verdict, but live free minus the
		// job's margin is short. Contract detail template.
		sum := out.foreignFitSum
		if sum == "" {
			sum = "none recorded"
		}
		return fmt.Sprintf("%s: candidate %s: needs %dMB + margin %dMB, live free %dMB (foreign pids: %s)",
			req, out.foreignFitExt, j.Req.VRAMEachMB, jobFitMargin(j),
			out.foreignFitFree, sum)
	case reason == "runtime_mismatch":
		// Brief M: every VRAM-viable candidate runs a GPU runtime the
		// job's requirements.runtime excludes — name the candidate and
		// its actual runtime so the operator sees WHY no_fit would be
		// misleading.
		return fmt.Sprintf("%s: candidate %s runs runtime %q, job requires requirements.runtime %q",
			req, out.runtimeMismatchExt, out.runtimeMismatchRun, j.Req.Runtime)
	case reason == "capability_mismatch":
		// Brief O: every VRAM-viable candidate fails the job's
		// requirements.model / requirements.arch capability filter —
		// name the candidate and the device-vs-requested values.
		return fmt.Sprintf("%s: candidate %s: %s",
			req, out.capabilityMismatchExt, out.capabilityMismatchDetail)
	case viable < need:
		return fmt.Sprintf("%s: only %d fitting gpu slot(s) found (best %s has %dMB free)",
			req, viable, bestExt, bestFree)
	case reason == "fenced":
		return fmt.Sprintf("%s: only candidate %s (%dMB free) is fenced", req, bestExt, bestFree)
	case reason == "blocked_by_lease":
		// Issue #10: name the device that CAUSED the conflict (the first
		// sawLeased candidate — leased or slot-exhausted), not the
		// largest-VRAM candidate. For an arch-pinned job on a mixed
		// fleet the biggest card often cannot host the job at all;
		// printing it with "0/1 slots" reads as self-contradiction.
		ext := out.leasedExt
		if ext == "" {
			ext = bestExt
		}
		dev := f.byExt(ext)
		if l, ok := s.holdingLease(ext); ok {
			detail := fmt.Sprintf("%s: candidate %s (%dMB free) is held by lease %d (holder %s, tags %v)",
				req, ext, bestFree, l.ID, l.Holder, l.Tags)
			if dev != nil && dev.LastSeenPidSummary != "" {
				detail += fmt.Sprintf(" (foreign pids: %s)", dev.LastSeenPidSummary)
			}
			return detail
		}
		if dev != nil {
			return fmt.Sprintf("%s: candidate %s (%dMB free) is at max_concurrent (%d/%d job slots in use)",
				req, ext, bestFree, f.jobUse[ext], dev.MaxConcurrent)
		}
		return fmt.Sprintf("%s: candidate %s (%dMB free) is at max_concurrent", req, ext, bestFree)
	default:
		return fmt.Sprintf("%s: %d viable gpu slot(s) exist but no device set can host the job (best %s has %dMB free)",
			req, viable, bestExt, bestFree)
	}
}

// probeStaleDetail renders the probe_stale refusal detail (issue #94):
// the candidate's real pid summary plus the age of its last successful
// probe, so operators see WHY the foreign_work verdict is no longer
// trusted ("occupancy may be cleared").
func (s *Scheduler) probeStaleDetail(req string, out fitOutcome) string {
	age := "no successful probe timestamp is recorded for it"
	if out.probeStaleAgeS >= 0 {
		age = fmt.Sprintf("its last probe is %ds old", out.probeStaleAgeS)
	}
	sum := out.probeStaleSum
	if sum == "" {
		sum = "no pid summary stored"
	}
	return fmt.Sprintf("%s: candidate %s had foreign work (foreign pids: %s) but %s - occupancy may be cleared; check jobd hosts/devices freshness",
		req, out.probeStaleExt, sum, age)
}

// holdingLease finds the active lease holding extID, if any.
func (s *Scheduler) holdingLease(extID string) (store.Lease, bool) {
	leases, err := s.st.ActiveLeases()
	if err != nil {
		return store.Lease{}, false
	}
	for _, l := range leases {
		for _, ext := range l.DeviceIDs {
			if ext == extID {
				return l, true
			}
		}
	}
	return store.Lease{}, false
}

// ---------------------------------------------------------------- preemption

// tagsIntersect reports whether any tag appears in both lists.
func tagsIntersect(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

// preemptFrontLeases implements the interruptible-lease preemption flow for
// a queue-front job declaring may_preempt_tags ("3am model swap"). It runs
// BEFORE the fit check.
//
// Leases are blocking when they hold at least one device that is a
// VRAM-viable candidate for the job (right host, host pin, tags, not
// fenced, enough free VRAM). With no blocking leases it is a no-op
// (blocked=false, normal admission). If every blocking lease carries a tag
// the job may preempt, each is revoked within this same AdmitOnce call:
// preempt_requested event (grace noted in the detail) ->
// ReleaseLease(revoked) -> lease_revoked event, fleet lease marks cleared,
// blocked=false and the caller re-fits. If any blocking lease is
// non-interruptible for the job it is never preempted: blocked=true
// refuses the job with reason "blocked_by_lease".
func (s *Scheduler) preemptFrontLeases(f *fleet, j *store.Job, now int64) (bool, error) {
	leases, err := s.st.ActiveLeases()
	if err != nil {
		return false, fmt.Errorf("scheduler: ActiveLeases: %w", err)
	}
	var blocking []store.Lease
	for _, l := range leases {
		for _, ext := range l.DeviceIDs {
			if s.viableCandidate(f, j, ext) {
				blocking = append(blocking, l)
				break
			}
		}
	}
	if len(blocking) == 0 {
		return false, nil
	}
	for _, l := range blocking {
		if !tagsIntersect(l.Tags, j.MayPreemptTags) {
			return true, nil // non-interruptible hold: never preempted
		}
	}
	for _, l := range blocking {
		// Audit BEFORE revocation: preempt_requested first.
		s.logEvent(store.Event{
			Ts:         now,
			Actor:      "scheduler",
			Type:       "preempt_requested",
			EntityType: "lease",
			EntityID:   l.ID,
			Detail: map[string]any{
				"job_id":  j.ID,
				"holder":  l.Holder,
				"devices": l.DeviceIDs,
				"grace_s": s.opt.GraceTermS, // revocation follows within this admission pass
			},
		})
		if err := s.st.ReleaseLease(l.ID, "revoked", now); err != nil {
			return false, fmt.Errorf("scheduler: revoke lease %d for job %d: %w", l.ID, j.ID, err)
		}
		s.logEvent(store.Event{
			Ts:         now,
			Actor:      "scheduler",
			Type:       "lease_revoked",
			EntityType: "lease",
			EntityID:   l.ID,
			Detail: map[string]any{
				"job_id": j.ID,
				"holder": l.Holder,
				"state":  "revoked",
			},
		})
		for _, ext := range l.DeviceIDs {
			delete(f.lease, ext)
		}
	}
	return false, nil
}

// viableCandidate reports whether extID is a device the job could
// plausibly land on: on an up host matching its host pin and tags, not
// fenced, with enough free VRAM.
func (s *Scheduler) viableCandidate(f *fleet, j *store.Job, extID string) bool {
	for _, h := range f.hosts {
		if j.Req.HostPin != "" && j.Req.HostPin != h.Name {
			continue
		}
		for _, d := range f.byHost[h.ID] {
			if d.ExtID != extID || f.fenced[d.ExtID] {
				continue
			}
			// Tag gate on the host+device union so a lease revocation is
			// only plausible over a card the job can actually land on.
			if !hostDeviceTagsMatch(h, d, j.Req.Tags) {
				continue
			}
			// A card whose runtime/model/arch cannot satisfy the job
			// is not a plausible landing spot either (brief M + O):
			// revoking the lease over it would not make the job
			// schedulable.
			if !capabilityMatch(d, j) {
				continue
			}
			// A foreign-occupied device is not a plausible landing spot
			// either (unless the job's policy admits it): revoking the
			// lease over it would not make the job schedulable.
			if f.foreign[d.ExtID] != "" || d.ForeignOccupied {
				switch jobForeignPolicy(j) {
				case "ignore":
					// foreign occupancy skipped
				case "fit":
					if !f.fitAccepts(d, j) {
						continue
					}
				default: // block
					continue
				}
			}
			if d.VRAMFreeMB == nil || *d.VRAMFreeMB >= j.Req.VRAMEachMB {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------- ETA

// Estimate projects when a queued job will start: its position (running and
// admitted jobs in the same queue count ahead of it), the jobs blocking it
// with estimated remaining runtime, and the projected start second
// (now + sum of blocker remainings). Remaining time for a running blocker
// is max(0, est - (now - started_at)); a queued blocker counts its full
// estimate. The estimate per job is EstDurationS, else the duration median
// for its signature, else 3600.
//
// The projection clock is derived from store timestamps (running blockers'
// started_at, then the job's queued_at) so projections stay consistent with
// the recorded job timeline; wall time is only the fallback when the store
// holds no timestamps at all.
func (s *Scheduler) Estimate(jobID int64) (Estimate, error) {
	j, err := s.st.GetJob(jobID)
	if err != nil {
		return Estimate{}, fmt.Errorf("scheduler: Estimate(%d): %w", jobID, err)
	}
	if j == nil {
		return Estimate{}, fmt.Errorf("scheduler: Estimate(%d): job not found", jobID)
	}
	if j.State != "queued" {
		return Estimate{}, nil
	}
	front, err := s.st.QueueFront(j.Queue)
	if err != nil {
		return Estimate{}, fmt.Errorf("scheduler: Estimate(%d): QueueFront(%q): %w", jobID, j.Queue, err)
	}
	idx := 0
	for i := range front {
		if front[i].ID == jobID {
			idx = i
			break
		}
	}

	// Jobs already holding queue resources count ahead of the target.
	var ahead []store.Job
	now := j.QueuedAt
	for _, state := range []string{"running", "admitted"} {
		js, err := s.st.ListJobs(state, j.Queue)
		if err != nil {
			return Estimate{}, fmt.Errorf("scheduler: Estimate(%d): ListJobs(%s): %w", jobID, state, err)
		}
		for _, b := range js {
			ahead = append(ahead, b)
			if b.StartedAt != nil && *b.StartedAt > now {
				now = *b.StartedAt
			}
		}
	}

	est := Estimate{
		Position:   len(ahead) + idx + 1,
		QueueDepth: len(ahead) + len(front),
	}
	var sum int64
	appendBlocker := func(b *store.Job) {
		rem := s.estSeconds(b)
		if b.StartedAt != nil {
			elapsed := now - *b.StartedAt
			if elapsed < 0 {
				elapsed = 0
			}
			rem -= elapsed
			if rem < 0 {
				rem = 0
			}
		}
		est.Blockers = append(est.Blockers, Blocker{JobID: b.ID, EstRemainingS: rem})
		sum += rem
	}
	for i := range ahead {
		appendBlocker(&ahead[i])
	}
	for i := 0; i < idx; i++ {
		appendBlocker(&front[i])
	}
	if now <= 0 {
		now = time.Now().UTC().Unix()
	}
	proj := now + sum
	est.ProjectedStartS = &proj
	return est, nil
}

// ---------------------------------------------------------------- why

// WhyNotScheduled returns the last recorded refusal reason for jobID: one
// of the stable documented strings ("no_fit", "fenced", "not_before",
// "depends_on", "blocked_by_lease", "foreign_work", "probe_stale",
// "foreign_fit", "runtime_mismatch", "capability_mismatch",
// "unsatisfiable"), or "" when the job
// has no recorded refusal (admitted since, or never evaluated).
func (s *Scheduler) WhyNotScheduled(jobID int64) (string, error) {
	return s.why[jobID], nil
}

// WhyDetail returns the concrete detail line for the last refusal of jobID
// (device ids, MB numbers, lease holders, pid summaries - all from store
// state), or "" when there is none. The API layer renders it alongside
// WhyNotScheduled for the `why` endpoint.
func (s *Scheduler) WhyDetail(jobID int64) (string, error) {
	return s.whyDetail[jobID], nil
}
