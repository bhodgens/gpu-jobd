package store_test

// defaults_test.go covers brief R (2026-12-14 owner directive, new file):
// the store-layer submit defaults. CreateJob resolves an empty
// foreign_policy to 'fit' (not 'block'), explicit block/fit/ignore values
// round-trip untouched, the legacy Requirements.AllowForeign=true mapping
// to 'ignore' keeps its precedence over the new default, and the DB
// column default itself remains 'block' (no migration change — a raw
// insert without the column still reads back 'block').

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"

	"gpu-jobd/internal/store"
)

func defaultJob(key string, policy string) store.Job {
	return store.Job{
		IdempotencyKey: key,
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 1000},
		Command:        []string{"sleep", "1"},
		Submitter:      "defaults-test",
		Priority:       "normal",
		State:          "queued",
		QueuedAt:       100,
		CreatedAt:      100,
		ForeignPolicy:  policy,
	}
}

func TestCreateJobEmptyPolicyDefaultsToFit(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	id, err := st.CreateJob(defaultJob("def-empty", ""))
	if err != nil {
		t.Fatalf("CreateJob(empty policy) error = %v", err)
	}
	got, err := st.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob error = %v", err)
	}
	if got.ForeignPolicy != "fit" {
		t.Fatalf("empty-policy row = %q, want fit (brief R default)", got.ForeignPolicy)
	}
	if got.FitMarginMB != 2048 {
		t.Fatalf("fit_margin_mb = %d, want 2048 (unchanged default)", got.FitMarginMB)
	}
}

func TestCreateJobExplicitPoliciesRoundTrip(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	for _, policy := range []string{"block", "fit", "ignore"} {
		id, err := st.CreateJob(defaultJob("def-"+policy, policy))
		if err != nil {
			t.Fatalf("CreateJob(%s) error = %v", policy, err)
		}
		got, err := st.GetJob(id)
		if err != nil {
			t.Fatalf("GetJob(%s) error = %v", policy, err)
		}
		if got.ForeignPolicy != policy {
			t.Fatalf("explicit %q row = %q, want it honored exactly", policy, got.ForeignPolicy)
		}
	}
}

func TestCreateJobLegacyAllowForeignPrecedenceKept(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	// allow_foreign=true, no policy -> 'ignore' WINS over the fit default
	// (legacy mapping precedence unchanged by brief R).
	j := defaultJob("def-legacy", "")
	j.Req.AllowForeign = true
	id, err := st.CreateJob(j)
	if err != nil {
		t.Fatalf("CreateJob(legacy) error = %v", err)
	}
	got, _ := st.GetJob(id)
	if got.ForeignPolicy != "ignore" {
		t.Fatalf("allow_foreign legacy row = %q, want ignore", got.ForeignPolicy)
	}

	// allow_foreign=false, no policy -> the fit default applies.
	j = defaultJob("def-plain", "")
	id, err = st.CreateJob(j)
	if err != nil {
		t.Fatalf("CreateJob(plain) error = %v", err)
	}
	got, _ = st.GetJob(id)
	if got.ForeignPolicy != "fit" {
		t.Fatalf("plain row = %q, want fit", got.ForeignPolicy)
	}

	// Explicit policy still beats the boolean.
	j = defaultJob("def-both", "block")
	j.Req.AllowForeign = true
	id, err = st.CreateJob(j)
	if err != nil {
		t.Fatalf("CreateJob(both) error = %v", err)
	}
	got, _ = st.GetJob(id)
	if got.ForeignPolicy != "block" {
		t.Fatalf("explicit block + allow_foreign = %q, want block", got.ForeignPolicy)
	}
}

func TestDBColumnDefaultStillBlock(t *testing.T) {
	// Brief R pinned: no new migration — the column DEFAULT stays 'block';
	// only CreateJob's empty-value resolution changed. A raw INSERT that
	// omits the column must still land 'block'.
	dir := t.TempDir()
	path := dir + "/jobd.db"
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open error = %v", err)
	}
	defer st.Close()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO job (idempotency_key, queue, command, submitter, state, queued_at, created_at)
		VALUES ('raw-insert', 'gpu', '["true"]', 'raw', 'queued', 10, 10)`); err != nil {
		t.Fatalf("raw insert error = %v", err)
	}
	var policy string
	if err := db.QueryRow(`SELECT foreign_policy FROM job WHERE idempotency_key = 'raw-insert'`).Scan(&policy); err != nil {
		t.Fatalf("read raw row error = %v", err)
	}
	if policy != "block" {
		t.Fatalf("raw-insert column default = %q, want block (unchanged)", policy)
	}
}
