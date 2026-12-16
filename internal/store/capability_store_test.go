package store_test

// capability_store_test.go (brief O, new file only): the new
// requirements.model and requirements.arch strings ride the existing
// requirements JSON column — no schema migration — and round-trip
// through CreateJob/GetJob, including the empty (= any) defaults and
// coexistence with the other dimensions.

import (
	"testing"

	"gpu-jobd/internal/store"
)

func TestRequirementsModelArchJSONRoundTrip(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tests := []struct {
		name  string
		model string
		arch  string
	}{
		{"empty = any", "", ""},
		{"model only", "3090", ""},
		{"arch only", "", "sm_70"},
		{"model + arch", "v100", "gfx1201"},
		{"raw vendor string", "NVIDIA GeForce RTX 3090", "SM_86"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, err := st.CreateJob(store.Job{
				IdempotencyKey: "cap-" + tc.name,
				Queue:          "gpu",
				Req: store.Requirements{
					GPUs:    1,
					Runtime: "cuda",
					Model:   tc.model,
					Arch:    tc.arch,
					Tags:    []string{"work"},
				},
				Command:   []string{"bash", "-lc", "echo hello world"},
				Submitter: "storetest",
				State:     "queued",
			})
			if err != nil {
				t.Fatalf("CreateJob: %v", err)
			}
			got, err := st.GetJob(id)
			if err != nil || got == nil {
				t.Fatalf("GetJob(%d): %v (%v)", id, got, err)
			}
			if got.Req.Model != tc.model {
				t.Fatalf("Req.Model = %q, want %q", got.Req.Model, tc.model)
			}
			if got.Req.Arch != tc.arch {
				t.Fatalf("Req.Arch = %q, want %q", got.Req.Arch, tc.arch)
			}
			// the rest of the requirements survive alongside them
			if got.Req.GPUs != 1 || got.Req.Runtime != "cuda" ||
				len(got.Req.Tags) != 1 || got.Req.Tags[0] != "work" {
				t.Fatalf("Req = %+v, want GPUs=1 runtime=cuda tags=[work] preserved", got.Req)
			}
		})
	}
}
