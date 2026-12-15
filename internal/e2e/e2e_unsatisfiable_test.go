package e2e_test

// e2e_unsatisfiable_test.go proves the brief N incident shape end to end
// through the full broker stack (store + scheduler + Fake transport):
// a queued job whose requirements can never statically match any device
// (requirements.tags=["cuda"] — probes never set device tags; the incident
// job 328) must NOT starve the queue behind it. Under the old walk it sat
// at the head as a backfill blocker and accrued one store_decision refusal
// event per poll tick (14,145 in 12.5h). After the fix it refuses with the
// stable reason 'unsatisfiable', never registers a blocker, later jobs are
// admitted and run in the same tick, and its refusal is recorded once.

import (
	"testing"

	"gpu-jobd/internal/store"
)

func TestUnsatisfiableHeadFlowsAround(t *testing.T) {
	r := newRig(t)
	now := int64(1_700_000_000)

	// Head: the incident shape — a tag no device/host label in the fleet
	// can ever carry. Long estimate so the OLD backfill guard would have
	// refused the 2h tail behind it.
	headID, err := r.st.CreateJob(store.Job{
		IdempotencyKey: "N-head",
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 10000, Tags: []string{"cuda"}},
		Command:        []string{"sleep", "1"},
		Submitter:      "e2e",
		Priority:       "normal",
		EstDurationS:   iptr(4 * 3600),
		State:          "queued",
		QueuedAt:       now,
		CreatedAt:      now,
	})
	if err != nil {
		t.Fatalf("CreateJob(head): %v", err)
	}

	// Tail: legitimate job, est longer than the head's — only flows if the
	// head registers no blocker.
	tailID, err := r.st.CreateJob(store.Job{
		IdempotencyKey: "N-tail",
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: 1, VRAMEachMB: 10000},
		Command:        []string{"sleep", "1"},
		Submitter:      "e2e",
		Priority:       "normal",
		EstDurationS:   iptr(2 * 3600),
		State:          "queued",
		QueuedAt:       now,
		CreatedAt:      now,
	})
	if err != nil {
		t.Fatalf("CreateJob(tail): %v", err)
	}

	if !admit(t, r, now)[tailID] {
		w, _ := r.sched.WhyNotScheduled(tailID)
		d, _ := r.sched.WhyDetail(tailID)
		t.Fatalf("tail job %d starved behind the impossible head (why %q / %s)", tailID, w, d)
	}
	wantState(t, r, headID, "queued")

	w, err := r.sched.WhyNotScheduled(headID)
	if err != nil {
		t.Fatalf("WhyNotScheduled(head): %v", err)
	}
	if w != "unsatisfiable" {
		t.Fatalf("head why = %q, want unsatisfiable", w)
	}
	d, _ := r.sched.WhyDetail(headID)
	t.Logf("head why detail: %s", d)

	// Tail runs to completion — the fleet genuinely flows around the head.
	poll(t, r, now)
	finishJob(t, r, tailID, 0, now+10)
	wantState(t, r, tailID, "done")

	// Refusal-event dedup: many ticks, still exactly ONE store_decision
	// refusal event on the head (pre-fix: one per tick).
	for i := int64(0); i < 5; i++ {
		poll(t, r, now+i)
		admit(t, r, now+i)
	}
	events, err := r.st.EventsFor("job", headID)
	if err != nil {
		t.Fatalf("EventsFor(head): %v", err)
	}
	refusals := 0
	for _, e := range events {
		if e.Type == "store_decision" {
			if reason, _ := e.Detail["reason"].(string); reason != "" && reason != "admitted" {
				refusals++
			}
		}
	}
	if refusals != 1 {
		t.Fatalf("head refusal store_decision events = %d after 7 ticks, want exactly 1 (recorded on change only)", refusals)
	}
}
