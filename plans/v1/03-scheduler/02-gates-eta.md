# Scheduler Gates and ETA - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> The committed gate tests exist; rows F9 + F10 fail RED. Implement gates,
> preemption, Estimate, WhyNotScheduled so ALL F7-F10 pass UNMODIFIED.
> Do NOT commit. Do NOT use read_file on existing source files. After
> writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** not_before + depends_on gates, interruptible-lease preemption, Estimate, WhyNotScheduled
- **Dependencies:** 01-core.md REVIEWED
- **Estimated Context:** 60K
- **Budget:** wall 25m | tool calls 100 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** B (sequential after 01 - same package)

## Goal

Time/dependency gating inside admission, the "3am model swap" preemption flow (front job with may_preempt_tags revokes interruptible leases after a grace window), queue-position ETA with median projection, and a concrete why-not-scheduled answer.

## Context

- internal/scheduler/scheduler.go - from 01-core.md; AdmitOnce already walks FIFO and calls gate hooks (or you add them - extend, do not restructure the passing F7/F8 behavior).
- Gate file internal/scheduler/scheduler_test.go - ground truth for T4/T5 rows.
- docs/api.md estimate + why sections - response semantics.

## Verified Anchors

- plans/v1/master.md C3 - Estimate{Position, QueueDepth int; Blockers []Blocker; ProjectedStartS *int64}, Blocker{JobID, EstRemainingS int64}.
- internal/scheduler/scheduler_test.go T4/T5 - exact expectations; stable reason strings "not_before", "depends_on", "blocked_by_lease".
- internal/store/events.go (from 01-store/02) - AddEvent with type preempt_requested.

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
// completes C3:
func (s *Scheduler) Estimate(jobID int64) (Estimate, error)
func (s *Scheduler) WhyNotScheduled(jobID int64) (string, error)
// plus gates + preemption wired into AdmitOnce (same package, may add
// internal/scheduler/gates.go)
```

### What This Leaf Consumes

- C1: QueueFront, GetJob, DurationMedian, ActiveLeases, ReleaseLease(id, "revoked", ts), AddEvent (preempt_requested, lease_revoked).
- 01-core internals: admission walk + fit-check functions (same package - extend, keep F7/F8 green).

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | not_before + depends_on gates | Create: internal/scheduler/gates.go | `go test ./internal/scheduler/ -run 'TestNotBefore|TestDependsOn' -v` | stubs | GREEN | AdmitOnce(now) skips jobs with not_before > now (reason "not_before") without losing position; depends_on job non-terminal -> skip (reason "depends_on"); backfill jobs behind a not-yet-due job may still run (gates do not block backfill) |
| T2 | interruptible preemption | Modify: internal/scheduler/gates.go | `go test ./internal/scheduler/ -run TestPreempt -v` | - | GREEN | front job with may_preempt_tags=["interruptible"] blocked only by interruptible lease: AddEvent preempt_requested -> grace (GraceTermS, but under Fake tests the lease revokes within the same AdmitOnce call after event) -> ReleaseLease(revoked) -> admit. Non-interruptible lease -> reason "blocked_by_lease", no preemption |
| T3 | Estimate | Modify: internal/scheduler/gates.go | `go test ./internal/scheduler/ -run TestEstimate -v` | - | GREEN | position = index in QueueFront(queue) of job among queued; blockers = running+queued jobs ahead with EstRemainingS (running: est ?? median ?? 3600 minus elapsed; queued: full est); ProjectedStartS = now + sum(blockers' remaining) when job is the first admissible at that point |
| T4 | WhyNotScheduled | Modify: internal/scheduler/gates.go | `go test ./internal/scheduler/ -run TestWhy -v` (add TestWhyNotScheduledStrings in a NEW file scheduler_why_test.go if gate lacks a why-only row; assert gate's existing reasons via F9 rows) | - | returns first failing rule with detail: "no_fit: needs 16000MB free on one gpu; only candidate h1:gpu0 has 3400MB (foreign pid 31337 holds 33GB)" style - concrete device numbers + pids | Given blocked job; When WhyNotScheduled; Then concrete rule + numbers, not generic text |

## Self-Verification Checklist

- [ ] F7-F10 ALL GREEN unmodified
- [ ] Gates never reorder the queue (skipped jobs keep position)
- [ ] Preemption only targets interruptible-tagged leases
- [ ] gofmt + vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/scheduler/gates.go (+ scheduler.go if wired)
2. **Verify command + output:** `go test ./internal/scheduler/ -v` last 25 lines
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] All F7-F10 GREEN; gate files untouched
- [ ] WhyNotScheduled output includes device ids, MB numbers, pids (grep for hardcoded sample values - they must come from store state, not literals)
- [ ] Preemption emits preempt_requested event BEFORE revocation
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- Estimate remaining for running jobs: max(0, est - (now - started_at)).
- If ProjectedStartS cannot be computed (no estimates at all), return nil pointer - the API renders null.
