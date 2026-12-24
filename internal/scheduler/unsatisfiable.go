package scheduler

// unsatisfiable.go implements brief N: the static-unsatisfiability filter.
//
// Incident (production 2026-12-15): queued job 328 declared
// requirements.tags=["cuda"]. Tags are operator labels (host tags today,
// device labels set via `jobd device config --tags`); probes never write
// "cuda" anywhere in the fleet, so the job could NEVER match any device.
// Yet the walk treated it as an ordinary no_fit head: it registered a
// backfill blocker (a "projected start" for an impossible job), starved
// every legitimate job behind it, and accrued one store_decision refusal
// event per poll tick (14,145 events in 12.5h — the 1.2MB job_status
// payload).
//
// Fix: before the dynamic fit, test the job against the occupancy-free
// placement predicate over the whole registry. If no device can EVER
// match, refuse with the stable reason "unsatisfiable" naming the
// offending dimension(s) — and, exactly like the fence precedent, do NOT
// register a backfill blocker and do NOT stop the queue walk.

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"gpu-jobd/internal/store"
)

// reasonUnsatisfiable is the stable why reason for a job whose
// requirements can never statically match any device in the registry.
const reasonUnsatisfiable = "unsatisfiable"

// validRuntimes is the set of runtimes a probe can ever report for a
// device (docs/api.md: cuda|rocm|none). A requirements.runtime outside
// this set is a static contradiction independent of fleet composition —
// no device that could ever be registered matches it.
var validRuntimes = map[string]bool{"cuda": true, "rocm": true, "none": true}

// tagsSubset reports whether every want tag appears in have.
func tagsSubset(want, have []string) bool {
	for _, w := range want {
		found := false
		for _, h := range have {
			if h == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// staticMatch is the placement predicate with ALL occupancy state
// removed: kind fit (gpu devices host gpu-demand jobs), capability match
// (runtime/model/arch; mirrors capabilityMatch — brief M runtime plus
// brief O model substring and derived-arch), device tags (every required
// tag present in d.Tags), and vram_each_mb <= *d.VRAMTotalMB (nil total =
// never-probed = unknown = passes, mirroring the existing nil-free pass in
// fit). Fences, leases, job occupancy, foreign verdicts, probe freshness,
// live free VRAM, max_concurrent and host STATE are deliberately absent:
// they are dynamic/removable inputs the normal fit pass already weighs,
// and none of them may ever make a job "unsatisfiable".
func staticMatch(d store.Device, j *store.Job) bool {
	if d.Kind != "gpu" {
		return false
	}
	if !capabilityMatch(d, j) {
		return false
	}
	if !tagsSubset(j.Req.Tags, d.Tags) {
		return false
	}
	if j.Req.VRAMEachMB > 0 && d.VRAMTotalMB != nil && *d.VRAMTotalMB < j.Req.VRAMEachMB {
		return false
	}
	return true
}

// UsableVRAMCeiling answers, for a would-be submit, the most VRAM any
// candidate card could ever hand the job (owner ruling 2026-12-17, issue
// #7 companion): the usable IDLE free when the card is empty, or the
// idle-equivalent free when it would run — current free plus the declared
// VRAM of jobs already placed on it, which are released by the time a
// queued job is admitted. That last term is what allows dual tenancy: a
// shared card is never rejected merely because tenants are resident NOW.
//
// A card's ceiling is KNOWN only when the submit gate can bound it from
// above: a fresh ok probe, no foreign occupancy (foreign VRAM is not
// jobd-releasable and its exit is unknowable), and a non-nil free value.
// Any other candidate card (stale probe, foreign, never probed) makes the
// whole answer unknown — the gate must never reject on incomplete
// information, mirroring staticUnsat's conservatism. Returns
// (ceiling, bestExtID, known); known=false means "do not reject".
func (s *Scheduler) UsableVRAMCeiling(req store.Requirements) (int64, string, bool) {
	if req.GPUs <= 0 || req.VRAMEachMB <= 0 {
		return 0, "", false
	}
	now := time.Now().Unix()
	f, err := s.loadFleet(now)
	if err != nil {
		return 0, "", false
	}
	// Declared VRAM currently held by admitted/running placements per
	// device: released VRAM the queued job could see when it starts.
	demand := make(map[string]int64)
	for _, state := range []string{"admitted", "running"} {
		jobs, err := s.st.ListJobs(state, "")
		if err != nil {
			return 0, "", false
		}
		for _, j := range jobs {
			for _, ext := range j.DeviceIDs {
				demand[ext] += j.Req.VRAMEachMB
			}
		}
	}
	hostTags := make(map[int64][]string, len(f.allHosts))
	for i := range f.allHosts {
		hostTags[f.allHosts[i].ID] = f.allHosts[i].Tags
	}
	jj := &store.Job{Req: req}
	type cardCeiling struct {
		ceiling int64
		ext     string
	}
	var ceilings []cardCeiling
	for _, d := range f.allGpus {
		if req.HostPin != "" {
			pinned := false
			for i := range f.allHosts {
				if f.allHosts[i].ID == d.HostID && f.allHosts[i].Name == req.HostPin {
					pinned = true
					break
				}
			}
			if !pinned {
				continue
			}
		}
		// Candidate filter: capability + tags only. NOT staticMatch:
		// staticMatch caps vram at the card TOTAL, so a fleet-wide ask
		// above every total (40000 on a 32768-max fleet — the incident's
		// extreme case) would yield an empty pool and abstain exactly
		// when rejecting is most correct.
		if !capabilityMatch(d, jj) {
			continue
		}
		if !tagsSubset(req.Tags, unionTags(d.Tags, hostTags[d.HostID])) {
			continue
		}
		// Candidate: its ceiling must be knowable or the whole gate abstains.
		// The requirement is a KNOWN occupancy verdict on a fresh probe
		// (issue #9/migration 009): with an UNKNOWN verdict (hung GPU tool)
		// the free reading cannot yield a "when it would run" ceiling
		// (released demand unknowable). Broker-placed jobs do NOT disqualify
		// a card — their declared demand counts back (dual tenancy, below).
		// Abstain on foreign / stale / unknown.
		if _, isForeign := f.foreign[d.ExtID]; isForeign {
			return 0, "", false // releasable-by-scheduler ceiling unknowable
		}
		if d.OccupancyUnknown || !f.probeFresh(d) || d.VRAMFreeMB == nil {
			return 0, "", false // no authoritative reading to bound the card
		}
		ceilings = append(ceilings, cardCeiling{
			// free + released demand can never exceed the card total:
			// clamp so a fixture (free==total with a resident tenant)
			// cannot advertise phantom VRAM.
			ceiling: min64(*d.VRAMFreeMB+demand[d.ExtID], d.VRAMTotalMB),
			ext:     d.ExtID,
		})
	}
	// A gpus=N job needs N cards; the binding ceiling is the Nth-largest
	// per-card value. More cards requested than the (capable) pool holds
	// is a different static problem the admission filter already names.
	if len(ceilings) < req.GPUs || req.GPUs <= 0 {
		return 0, "", false // empty/short pool: incomplete fleet view, not impossible
	}
	sort.Slice(ceilings, func(i, j int) bool { return ceilings[i].ceiling > ceilings[j].ceiling })
	return ceilings[req.GPUs-1].ceiling, ceilings[req.GPUs-1].ext, true
}

// min64 clamps a ceiling to the card's known total; a nil total (never
// probed) imposes no cap.
func min64(v int64, cap *int64) int64 {
	if cap != nil && *cap < v {
		return *cap
	}
	return v
}

// idleObserved reports whether d's current free reading is an
// authoritative IDLE ceiling: a fresh ok probe seeing no broker placement,
// no foreign compute, no lease, and no fence. An idle card can never hand
// a job more free VRAM than the reading shows — firmware/driver
// reservations keep idle free permanently below total (issue #6: a 12288MB
// card idles at ~11898MB free, so a 12000MB demand passes the total-based
// staticMatch yet can NEVER pass the live-free dynamic fit). Every other
// card's future free is unknown (occupancy is removable), so it must stay
// a plain staticMatch candidate.
// idleObserved reports whether d's current free reading is an
// authoritative IDLE ceiling: a fresh ok probe with a KNOWN occupancy
// verdict (OccupancyUnknown false — issue #9/migration 009 tri-state) and
// no broker placement, foreign compute, lease, or fence. An idle card can
// never hand a job more free VRAM than the reading shows — firmware/driver
// reservations keep idle free permanently below total (issue #6: a 12288MB
// card idles at ~11898MB free, so a 12000MB demand passes the total-based
// staticMatch yet can NEVER pass the live-free dynamic fit). Every other
// card's future free is unknown (occupancy is removable), so it must stay
// a plain staticMatch candidate.
func (f *fleet) idleObserved(d store.Device) bool {
	if _, isForeign := f.foreign[d.ExtID]; isForeign {
		return false
	}
	if d.OccupancyUnknown {
		return false // issue #9: hung tool -> verdict unknown, no idle ceiling
	}
	return f.jobUse[d.ExtID] == 0 && !f.lease[d.ExtID] &&
		!f.fenced[d.ExtID] && !d.Fenced && f.probeFresh(d)
}

// staticUnsat classifies job j against the registry-wide static view.
// It returns (detail, true) when NO device in the fleet could ever match
// the job — the caller refuses with reason "unsatisfiable" and keeps the
// queue walk moving. Deliberate conservatism (each preserves today's
// dynamic behavior, which the gate tests pin):
//
//   - GPUs==0 jobs place on hosts, not cards (the existing need==0 path
//     ignores device matching entirely): never unsatisfiable here.
//   - An empty candidate pool (nothing registered yet, or the pinned
//     host has no gpu rows, or the pin names an unregistered host) means
//     the fleet view is incomplete, not the job impossible: NOT
//     unsatisfiable, so fresh brokers and pending registrations keep the
//     existing no_fit behavior.
//   - Host state is ignored (a down host can return — the issue #94 gate
//     test asserts no_fit, not unsatisfiable, for that case).
//   - A VALID runtime that no current device reports (e.g. "rocm" on a
//     cuda-only fleet) stays runtime_mismatch: fleet hardware changes
//     over time, and runtime_mismatch already never blocks backfill.
//     Only a runtime no probe could ever report ("metal") is static.
//   - The tag universe includes HOST tags as well as device tags: the
//     dynamic gate (hostDeviceTagsMatch) and this static filter both read
//     the host+device union, so ignoring either side would misclassify
//     satisfiable jobs. Widening the universe can only mark MORE jobs
//     satisfiable, never fewer.
func (f *fleet) staticUnsat(j *store.Job) (string, bool) {
	if j.Req.GPUs <= 0 {
		return "", false
	}

	// Candidate pool: gpu devices visible to the job. host_pin filters
	// the pool (brief: pin filtering happens at candidate-set
	// construction), NOT host state.
	poolHost, pinned := (*store.Host)(nil), j.Req.HostPin != ""
	if pinned {
		for i := range f.allHosts {
			if f.allHosts[i].Name == j.Req.HostPin {
				poolHost = &f.allHosts[i]
				break
			}
		}
		if poolHost == nil {
			return "", false // unregistered host may still be added
		}
	}
	hostTags := make(map[int64][]string, len(f.allHosts))
	for i := range f.allHosts {
		hostTags[f.allHosts[i].ID] = f.allHosts[i].Tags
	}
	var pool []store.Device
	for _, d := range f.allGpus {
		if pinned && d.HostID != poolHost.ID {
			continue
		}
		pool = append(pool, d)
	}
	if len(pool) == 0 {
		return "", false // nothing observed yet: incomplete fleet, not impossible job
	}

	// Count static candidates, tags widened with the host's labels.
	// A device that passes staticMatch but is OBSERVED IDLE with a fresh
	// probe reading whose free is below the demand is counted as
	// idle-short, not as a candidate: an idle card's free is its
	// permanent ceiling (issue #6), so the dynamic live-free fit can never
	// pass on it either. Busy/foreign/leased/stale cards keep candidate
	// status — their occupancy is removable and their future free unknown.
	candidates, labelOnly, idleShort := 0, 0, 0
	idleBest, idleBestExt := int64(-1), ""
	for _, d := range pool {
		tags := unionTags(d.Tags, hostTags[d.HostID])
		if !tagsSubset(j.Req.Tags, tags) {
			continue
		}
		labelOnly++ // passes tags; may still fail runtime/vram statically
		if staticMatch(d, j) {
			if j.Req.VRAMEachMB > 0 && f.idleObserved(d) &&
				d.VRAMFreeMB != nil && *d.VRAMFreeMB < j.Req.VRAMEachMB {
				idleShort++
				if *d.VRAMFreeMB > idleBest {
					idleBest, idleBestExt = *d.VRAMFreeMB, d.ExtID
				}
				continue
			}
			candidates++
		}
	}
	if candidates > 0 {
		return "", false
	}

	// Zero static candidates: name the offending dimension(s).
	var offenders []string
	// An impossible runtime value is static regardless of the pool — no
	// probe can ever report it (the api 400s unknown values on submit, so
	// this only catches rows predating validation or store-direct writes).
	if j.Req.Runtime != "" && !validRuntimes[j.Req.Runtime] {
		offenders = append(offenders, fmt.Sprintf(
			"runtime=%q is not a runtime any device can report (valid: cuda|rocm|none)",
			j.Req.Runtime))
	}
	// Tags: a required tag absent from the entire label universe of the
	// pool (device tags + host tags) can never be satisfied by the
	// fleet's current labels — the incident shape (tags=["cuda"]).
	if len(j.Req.Tags) > 0 {
		universe := map[string]bool{}
		for _, d := range pool {
			for _, t := range unionTags(d.Tags, hostTags[d.HostID]) {
				universe[t] = true
			}
		}
		for _, w := range j.Req.Tags {
			if !universe[w] {
				offenders = append(offenders, fmt.Sprintf("tags=%q unmatched", w))
			}
		}
	}
	// Model (brief O): no card in the pool reports a model containing the
	// requested substring (aliases included). Like a required tag, this
	// names an impossible label today; a later hardware change re-admits
	// the job on the next tick because the check runs every admission
	// pass, not once.
	if j.Req.Model != "" {
		found := false
		for _, d := range pool {
			if modelMatch(d, j.Req.Model) {
				found = true
				break
			}
		}
		if !found {
			offenders = append(offenders, fmt.Sprintf(
				"model=%q matches no device model in the pool", j.Req.Model))
		}
	}
	// Arch (brief O): no card's derived capability string (probe GFX
	// tag or model table) equals the requested architecture. Folded into
	// the static filter so an impossible arch head flows around like a
	// tag instead of registering a backfill blocker; unknown-model
	// devices derive arch "" and never match an arch requirement
	// (fail-safe).
	if j.Req.Arch != "" {
		found := false
		for _, d := range pool {
			if archMatch(d, j.Req.Arch) {
				found = true
				break
			}
		}
		if !found {
			offenders = append(offenders, fmt.Sprintf(
				"arch=%q matches no device's known compute architecture", j.Req.Arch))
		}
	}
	// VRAM: every card's known total is below the per-card demand.
	if j.Req.VRAMEachMB > 0 {
		largest, largestExt := int64(-1), ""
		allKnown := true
		for _, d := range pool {
			if d.VRAMTotalMB == nil {
				allKnown = false // unknown total passes statically
				continue
			}
			if *d.VRAMTotalMB > largest {
				largest, largestExt = *d.VRAMTotalMB, d.ExtID
			}
		}
		if allKnown && largest >= 0 && j.Req.VRAMEachMB > largest {
			offenders = append(offenders, fmt.Sprintf(
				"vram_each_mb=%d exceeds every card total (largest %s %dMB)",
				j.Req.VRAMEachMB, largestExt, largest))
		}
	}
	// Idle-ceiling (issue #6): a card passes the total-based filter but a
	// fresh IDLE probe shows free < demand. Idle free is that card's
	// permanent VRAM ceiling, so the dynamic live-free fit can never pass
	// there either. Reached only when candidates == 0, i.e. every tag/
	// model/runtime-capable card in the pool is idle-short.
	if idleShort > 0 {
		plural := ""
		if idleShort > 1 {
			plural = "s"
		}
		offenders = append(offenders, fmt.Sprintf(
			"vram_each_mb=%d exceeds the observed idle free of every otherwise-matching card%s (emptiest idle %s shows only %dMB free)",
			j.Req.VRAMEachMB, plural, idleBestExt, idleBest))
	}
	// A valid runtime absent from every device is NOT static (hardware
	// changes; runtime_mismatch owns that refusal and never blocks
	// backfill either). If tags+vram alone were satisfiable and only the
	// runtime narrowed the set to zero, defer to the dynamic path.
	if len(offenders) == 0 && labelOnly > 0 {
		return "", false
	}
	if len(offenders) == 0 {
		// Every dimension passes somewhere but no single device passes
		// them jointly (e.g. tag A lives on one host's labels, tag B on
		// another's): still "no device can ever match" today.
		offenders = []string{"requirements jointly match no device (no single dimension is the blocker)"}
	}
	return f.unsatDetail(j, pool, offenders), true
}

// unsatDetail renders the contract detail line from store data only:
// demand summary, the named offending dimensions, the fleet's known
// device/host labels and probe runtimes, and the host pin when set.
func (f *fleet) unsatDetail(j *store.Job, pool []store.Device, offenders []string) string {
	req := fmt.Sprintf("needs %d gpu(s)", j.Req.GPUs)
	if j.Req.VRAMEachMB > 0 {
		req += fmt.Sprintf(" with %dMB each", j.Req.VRAMEachMB)
	}
	var devTags, hostTagsSeen, runtimes []string
	tagSeen, hostSeen, rtSeen := map[string]bool{}, map[string]bool{}, map[string]bool{}
	hostTags := make(map[int64][]string, len(f.allHosts))
	for i := range f.allHosts {
		hostTags[f.allHosts[i].ID] = f.allHosts[i].Tags
	}
	for _, d := range pool {
		if !rtSeen[d.Runtime] {
			rtSeen[d.Runtime] = true
			runtimes = append(runtimes, d.Runtime)
		}
		for _, t := range d.Tags {
			if !tagSeen[t] {
				tagSeen[t] = true
				devTags = append(devTags, t)
			}
		}
		for _, t := range hostTags[d.HostID] {
			if !hostSeen[t] {
				hostSeen[t] = true
				hostTagsSeen = append(hostTagsSeen, t)
			}
		}
	}
	sort.Strings(devTags)
	sort.Strings(hostTagsSeen)
	sort.Strings(runtimes)
	fmtList := func(v []string) string {
		if len(v) == 0 {
			return "[none]"
		}
		return "[" + strings.Join(v, ",") + "]"
	}
	detail := fmt.Sprintf("%s: no device in the fleet can ever match (static filter): %s (known device tags: %s; known host tags: %s; runtimes: %s)",
		req, strings.Join(offenders, ", "), fmtList(devTags), fmtList(hostTagsSeen), fmtList(runtimes))
	if j.Req.HostPin != "" {
		detail += fmt.Sprintf(" host_pin=%q", j.Req.HostPin)
	}
	return detail
}

// unionTags concatenates two tag slices (values are read-only here).
func unionTags(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	if len(a) == 0 {
		return b
	}
	out := make([]string, 0, len(a)+len(b))
	out = append(out, a...)
	return append(out, b...)
}

// byExt returns the device row for extID across the whole registry, or
// nil when absent. Used by the refusal-detail renderers to pull the
// CONFLICTED device's fields (issue #10) rather than the generic
// largest-VRAM candidate.
func (f *fleet) byExt(extID string) *store.Device {
	for i := range f.allGpus {
		if f.allGpus[i].ExtID == extID {
			return &f.allGpus[i]
		}
	}
	return nil
}
