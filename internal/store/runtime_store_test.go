package store_test

// runtime_store_test.go (brief M, new file only): Requirements.runtime is
// carried through the requirements JSON column round trip — no schema
// migration needed — including the empty default and every enum value.

import (
	"testing"

	"gpu-jobd/internal/store"
)

func TestRequirementsRuntimeJSONRoundTrip(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tests := []struct {
		name    string
		runtime string
	}{
		{"empty = any", ""},
		{"cuda", "cuda"},
		{"rocm", "rocm"},
		{"none", "none"},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, err := st.CreateJob(store.Job{
				IdempotencyKey: "rt-" + tc.name,
				Queue:          "gpu",
				Req: store.Requirements{
					GPUs:    1,
					Runtime: tc.runtime,
					Tags:    []string{"work"},
				},
				Command:   []string{"bash", "-lc", "echo hello world"},
				Submitter: "storetest",
				State:     "queued",
			})
			if err != nil {
				t.Fatalf("CreateJob: %v", err)
			}
			if id <= 0 {
				t.Fatalf("CreateJob id = %d, want > 0", id)
			}
			got, err := st.GetJob(id)
			if err != nil || got == nil {
				t.Fatalf("GetJob(%d): %v (%v)", id, got, err)
			}
			// iota guard: unrelated tests may create jobs first
			_ = i
			if got.Req.Runtime != tc.runtime {
				t.Fatalf("Req.Runtime = %q, want %q", got.Req.Runtime, tc.runtime)
			}
			// the rest of the requirements survive alongside it
			if got.Req.GPUs != 1 || len(got.Req.Tags) != 1 || got.Req.Tags[0] != "work" {
				t.Fatalf("Req = %+v, want GPUs=1 tags=[work] preserved", got.Req)
			}
		})
	}
}
