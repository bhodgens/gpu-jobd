package api

import (
	"fmt"

	"gpu-jobd/internal/store"
)

// submit_shape.go implements the brief S strict submit decode: the raw
// POST /v1/jobs body is inspected as map[string]any BEFORE the typed
// decode, so an agent that sends FLAT requirement keys at the top level
// ({"gpus":1,...} instead of {"requirements":{"gpus":1,...}}) never
// silently decodes into a zero Requirements and admits an unleased job
// (incident 2026-12-14, job 214).
//
// Policy (locked by brief S):
//   - flat requirement keys with NO requirements object  -> lift them into
//     a synthesized requirements object and accept, recording a
//     store_decision {action:'normalized', reason:'flat_requirements'}
//     event on the created job (submitShape's normalized flag);
//   - flat requirement keys WHILE a requirements object exists -> 400
//     telling the submitter to nest (host_pin excepted: it is a
//     documented top-level SubmitRequest field);
//   - an explicit wrong-typed requirements value -> 400 (the typed decode
//     catches wrong-typed leaf values, e.g. "gpus": "one").

// flatRequirementKeys are the known requirements field names that a
// sloppy caller may place at the top level of the submit body.
// ZeroRequirementsMessage (api 400, CLI pre-check and MCP guidance)
// shares one sentence across the three surfaces.
var flatRequirementKeys = []string{
	"gpus", "vram_each_mb", "mem_mb", "cpus", "tags", "host_pin", "runtime", "model", "arch", "allow_foreign",
}

// ZeroRequirementsMessage is the shared guidance text (api 400, CLI
// pre-check, MCP pass-through) for an all-zero requirements submit.
const ZeroRequirementsMessage = "requirements are all zero; state what you need (gpus/vram/mem/cpus/runtime/model/arch) or submit to the cpu queue"

// flatKeyPresent reports whether raw holds any of the flat requirement
// keys.
func flatKeyPresent(raw map[string]any) string {
	for _, k := range flatRequirementKeys {
		if _, ok := raw[k]; ok {
			return k
		}
	}
	return ""
}

// submitShape inspects the raw decoded submit body and returns:
//
//	normalized  true when flat keys were lifted into a synthesized
//	            requirements object (the caller must record the
//	            store_decision 'flat_requirements' event on fresh submits)
//	errMsg      non-empty -> HTTP 400 with that message
//
// The lifted values are copied verbatim so explicitly wrong-typed values
// (the incident's other failure half: a typo'd number silently zeroing)
// still fail the subsequent typed decode with a 400.
func submitShape(raw map[string]any) (normalized bool, errMsg string) {
	if reqAny, present := raw["requirements"]; present && reqAny != nil {
		if _, isObj := reqAny.(map[string]any); !isObj {
			return false, "requirements must be a JSON object"
		}
		// requirements object exists: a flat sibling key other than the
		// documented top-level host_pin is ambiguous input, reject.
		for _, k := range flatRequirementKeys {
			if k == "host_pin" {
				continue
			}
			if _, ok := raw[k]; ok {
				return false, fmt.Sprintf("flat requirements key %q at top level alongside a \"requirements\" object; nest it under \"requirements\" (did you mean requirements.%s?)", k, k)
			}
		}
		return false, ""
	}
	// No (usable) requirements object. Lift any flat keys present; an
	// absent-or-null 'requirements' key must not shadow the lift.
	key := flatKeyPresent(raw)
	if key == "" {
		return false, ""
	}
	lifted := make(map[string]any, len(flatRequirementKeys))
	for _, k := range flatRequirementKeys {
		if v, ok := raw[k]; ok {
			lifted[k] = v
		}
	}
	delete(raw, "requirements") // drop a null placeholder if present
	raw["requirements"] = lifted
	return true, ""
}

// requirementsZero reports whether r constrains nothing: every numeric
// dimension is 0 and the tag list, host pin, runtime and the brief O
// capability strings (model, arch) are empty. allow_foreign is
// deliberately NOT a dimension — opting into foreign occupancy does not
// state what resources the job needs.
func requirementsZero(r store.Requirements) bool {
	return r.GPUs == 0 && r.VRAMEachMB == 0 && r.MemMB == 0 && r.CPUs == 0 &&
		len(r.Tags) == 0 && r.HostPin == "" && r.Runtime == "" &&
		r.Model == "" && r.Arch == ""
}
