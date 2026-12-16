package scheduler

// capability.go implements brief O: capability-based device targeting.
//
// Owner directive (2026-12-16): device KEYS are probe-order
// ("socrates:0/1/2") and NOT stable — after a hardware change the 3090
// became socrates:0 and the V100 renumbered to :1, silently re-pointing
// anything that pinned by ordinal index. Jobs must target CAPABILITY:
// GPU model (requirements.model, case-insensitive substring against the
// probe's device model), compute architecture (requirements.arch, e.g.
// sm_86 / sm_70 / gfx1201) and runtime. The ext_id remains the device
// identity for leases/logs (docs/data-model.md carries the stability
// warning), but placement filters never read device_key.
//
// The two tables below are deliberately tiny and documented; extending
// support for new cards is a one-line map entry, and an unknown model
// degrades to arch == "" (arch-matched jobs then never match that card —
// fail-safe, matching by capability never guesses).

import (
	"fmt"
	"strings"

	"gpu-jobd/internal/store"
)

// modelAliases maps a requested model substring to ADDITIONAL model
// substrings that name the same physical card. The primary match path is
// always the raw case-insensitive substring against device.Model; aliases
// only add synonyms the vendor string does not contain. v100 -> pg500:
// the Tesla V100 cards in the fleet report as "Tesla PG500-216" after the
// socrates hardware change, so a "v100" request must still find them.
var modelAliases = map[string][]string{
	"v100":  {"pg500"},
	"pg500": {"v100"},
}

// archRule is one model-substring -> compute-architecture mapping.
type archRule struct {
	substr string
	arch   string
}

// modelArch maps a (lowercase) model substring to the CUDA/ROCm compute
// architecture a card of that model exposes — the fallback when the
// probe itself did not report one (the rocm GFX Version path lands in
// DeviceReport.Arch). Keys are matched as substrings of device.Model in
// RULE ORDER (first hit wins) so overlapping keys stay deterministic.
// Unknown models derive arch "" — the scheduler never guesses a hardware
// generation.
var modelArch = []archRule{
	{"3090", "sm_86"},
	{"3060", "sm_86"},
	{"v100", "sm_70"},
	{"pg500", "sm_70"},
	{"r9700", "gfx1201"},
	{"8060s", "gfx1151"},
}

// modelSlug names the auto-tag 'model:<slug>' for a device: the known
// short key whose substring hit, else the whole model lowercased with
// non-alphanumeric runs collapsed to '-'. Only used for queryable
// metadata tags (jobd devices), never for matching.
func modelSlug(model string) string {
	lower := strings.ToLower(model)
	// Prefer the most specific known key that matches.
	keys := []string{"3090", "3060", "pg500", "v100", "r9700", "8060s"}
	for _, k := range keys {
		if strings.Contains(lower, k) {
			if k == "pg500" {
				return "v100" // canonical name of the same card
			}
			if k == "8060s" {
				return "strix"
			}
			return k
		}
	}
	var b strings.Builder
	prevDash := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// deviceArch resolves the capability string for a device: the
// authoritative probe-derived 'arch:<x>' tag when present (the ROCm
// path: rocm-smi --showproductname GFX Version), else the model-derived
// architecture from modelArch, else "" (unknown).
func deviceArch(d store.Device) string {
	for _, t := range d.Tags {
		if v, ok := strings.CutPrefix(t, "arch:"); ok && v != "" {
			return strings.ToLower(v)
		}
	}
	lower := strings.ToLower(d.Model)
	for _, rule := range modelArch {
		if strings.Contains(lower, rule.substr) {
			return rule.arch
		}
	}
	return ""
}

// autoDeviceTags returns the probe-owned auto tags for a device:
// arch:<x>, runtime:<rt>, model:<slug>. probeArch is the architecture the
// probe itself reported (DeviceReport.Arch — the rocm GFX Version path);
// when empty, the model table fallback in deviceArch derives it.
// RegisterHost unions these with the operator tags already stored on the
// row; the scheduler package owns the prefixes, so a re-probe replaces
// only auto-prefixed tags and never clobbers operator labels.
func autoDeviceTags(d store.Device, probeArch string) []string {
	var out []string
	arch := strings.ToLower(probeArch)
	if arch == "" {
		// Tag-first resolution picks up nothing on a fresh probe row;
		// fall back to the model table.
		lower := strings.ToLower(d.Model)
		for _, rule := range modelArch {
			if strings.Contains(lower, rule.substr) {
				arch = rule.arch
				break
			}
		}
	}
	if arch != "" {
		out = append(out, "arch:"+arch)
	}
	if d.Runtime != "" {
		out = append(out, "runtime:"+d.Runtime)
	}
	if slug := modelSlug(d.Model); slug != "" {
		out = append(out, "model:"+slug)
	}
	return out
}

// mergeAutoTags rebuilds a device tag list from the stored tags plus the
// freshly derived auto tags: stored tags carrying an auto prefix are
// dropped (they are probe-owned and re-derived every probe), operator
// tags survive untouched, and the new auto tags are appended in
// arch/runtime/model order. Deterministic (no map iteration).
func mergeAutoTags(stored []string, d store.Device, probeArch string) []string {
	out := make([]string, 0, len(stored)+3)
	for _, t := range stored {
		if !isAutoTag(t) {
			out = append(out, t)
		}
	}
	return append(out, autoDeviceTags(d, probeArch)...)
}

// isAutoTag reports whether a tag is probe-owned (auto: prefix).
func isAutoTag(tag string) bool {
	for _, p := range []string{"arch:", "runtime:", "model:"} {
		if strings.HasPrefix(tag, p) {
			return true
		}
	}
	return false
}

// modelMatch reports whether device d satisfies a requirements.model
// term: case-insensitive substring of the term (or any alias synonym) in
// d.Model. An empty requirement matches every device.
func modelMatch(d store.Device, want string) bool {
	if want == "" {
		return true
	}
	lower := strings.ToLower(d.Model)
	term := strings.ToLower(want)
	if strings.Contains(lower, term) {
		return true
	}
	for _, alias := range modelAliases[term] {
		if strings.Contains(lower, alias) {
			return true
		}
	}
	return false
}

// archMatch reports whether device d satisfies a requirements.arch term:
// exact (case-insensitive) match against the derived capability string.
// An empty requirement matches every device. A device whose architecture
// cannot be derived NEVER matches an arch requirement — fail-safe, the
// scheduler does not guess hardware generations from partial data.
func archMatch(d store.Device, want string) bool {
	if want == "" {
		return true
	}
	got := deviceArch(d)
	return got != "" && strings.EqualFold(got, want)
}

// capabilityVerdict returns the failing capability dimension for device
// d against job j — "runtime", "model", or "arch" — or "" when the
// device satisfies all three. runtimeMatch keeps its own dimension so
// the stable reason 'runtime_mismatch' stays byte-compatible for
// regression (brief M); model and arch fold under the new stable reason
// 'capability_mismatch' (brief O).
func capabilityVerdict(d store.Device, j *store.Job) string {
	if !runtimeMatch(d, j) {
		return "runtime"
	}
	if !modelMatch(d, j.Req.Model) {
		return "model"
	}
	if !archMatch(d, j.Req.Arch) {
		return "arch"
	}
	return ""
}

// capabilityMatch reports whether d passes every capability dimension of
// j (runtime + model + arch). The one entry point the placement filters
// (placeable/fit/staticMatch/viableCandidate) call.
func capabilityMatch(d store.Device, j *store.Job) bool {
	return capabilityVerdict(d, j) == ""
}

// capabilityMismatchText renders the concrete brief O detail for a
// model/arch refusal from store data: the device's actual value versus
// what the job requested. verdict is "model" or "arch".
func capabilityMismatchText(d store.Device, j *store.Job, verdict string) string {
	switch verdict {
	case "model":
		return fmt.Sprintf("device model %q does not match requirements.model %q",
			d.Model, j.Req.Model)
	case "arch":
		got := deviceArch(d)
		if got == "" {
			return fmt.Sprintf("device model %q has no known compute architecture, job requires requirements.arch %q",
				d.Model, j.Req.Arch)
		}
		return fmt.Sprintf("device arch %s (model %q), job requires requirements.arch %q",
			got, d.Model, j.Req.Arch)
	}
	return ""
}
