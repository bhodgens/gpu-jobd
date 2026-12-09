# Scheduler Test Gate - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> Write TESTS ONLY. Tests must fail RED for missing-implementation reasons.
> Do NOT write implementation. Do NOT commit. Do NOT use read_file on
> existing source files. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** Contract test suite for internal/scheduler (gate rows F7-F10)
- **Dependencies:** branches 01-store and 02-transport COMPLETE (store.Store + transport.NewFake exist). If those branches have not landed when this leaf dispatches, STOP and report BLOCKED.
- **Estimated Context:** 55K
- **Budget:** wall 25m | tool calls 80 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** A

## Goal

Tests in `internal/scheduler/scheduler_test.go` (package scheduler_test) covering FIFO admission, fit, backfill, fences, exclusivity, not_before, depends_on, interruptible preemption, and ETA - all against store.Open(":memory:") + transport.NewFake(). Deterministic: every test passes explicit now timestamps; no sleeps.

## Context

- Contract C3 in ../../master.md - Scheduler API under test.
- Contract C1 (store) and C2 (transport Fake seams) - the fixtures available.

## Verified Anchors

- plans/v1/master.md "### C3: scheduler package" - New(st, tp, opts), AdmitOnce(ctx, now), PollOnce(ctx, now), Estimate, WhyNotScheduled, Estimate/Blocker structs.
- plans/v1/master.md C2 Fake seams - SetProbe, Finish(pid, code), Launched(host).

## Interface Contracts (From Parent)

### What This Leaf Exposes

`internal/scheduler/scheduler_test.go` (package scheduler_test) with a `newFixture(t)` helper: :memory: store + NewFake + host 'h1' with 2 GPUs (V100 32GB, RTX 3060 12GB) + cpu_pool, registered via RegisterHost after SetProbe.

### What This Leaf Consumes

- C3 verbatim: scheduler.New(st, tp, scheduler.Options{...}), s.RegisterHost(store.Host{...}), s.AdmitOnce(ctx, now), s.PollOnce(ctx, now), s.Estimate(id), s.WhyNotScheduled(id).
- C1: store.Open, store.CreateJob with Requirements{GPUs, VRAMEachMB, Tags, HostPin}, store.SetFence, store.CreateLease with Tags ["interruptible"].
- C2: transport.NewFake + seams.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | F7 FIFO + fit | Create: internal/scheduler/scheduler_test.go | `go test ./internal/scheduler/ -run 'TestAdmitFIFO|TestFitCheck' -v` | scheduler.New undefined | GREEN | Given 3 jobs (A 32GB, B 12GB, C 12GB) on 32GB+12GB host; When AdmitOnce; Then A admitted (not B - first-fit FIFO: A fits GPU0), B admitted GPU1, C queued (no free). Job needing 2 GPUs on 1-GPU-fleet stays queued |
| T2 | F7 backfill | Modify: internal/scheduler/scheduler_test.go | `go test ./internal/scheduler/ -run TestBackfill -v` | - | GREEN | Given running 4h job on only GPU + queued 3h job needing that GPU + backfill 1h job behind it; When AdmitOnce; Then backfill job runs; queued 3h job still ahead of nothing (position held). Given backfill job est 5h > blocker remaining 4h; Then backfill job NOT admitted |
| T3 | F8 fence + max_concurrent | Modify: internal/scheduler/scheduler_test.go | `go test ./internal/scheduler/ -run 'TestFence|TestMaxConcurrent' -v` | - | GREEN | Given fence on GPU0; When AdmitOnce; Then no admission to GPU0; WhyNotScheduled cites fence. Given device max_concurrent=1 with active lease (non-interruptible); Then no second job admits |
| T4 | F9 gates + preemption | Modify: internal/scheduler/scheduler_test.go | `go test ./internal/scheduler/ -run 'TestNotBefore|TestDependsOn|TestPreempt' -v` | - | GREEN | Given not_before=now+1000; When AdmitOnce(now); Then queued; AdmitOnce(now+1001) admits. Given depends_on=running job; Then queued until that job terminal via PollOnce(Finish). Given interruptible lease on needed GPU + front job may_preempt=["interruptible"]; When AdmitOnce; Then preempt_requested event + lease revoked + job admitted; non-interruptible lease NOT preempted (job stays queued) |
| T5 | F10 ETA | Modify: internal/scheduler/scheduler_test.go | `go test ./internal/scheduler/ -run TestEstimate -v` | - | GREEN | Given queue [running(est remaining via est 1800), queued2, queued3]; When Estimate(queued2); Then Position=2, QueueDepth=3, Blockers non-empty, ProjectedStartS ~= now+1800. Given duration samples median 600 for signature + est unset; Then projection uses 600 |

All timestamps literal ints; ctx = context.Background(); Options{PollIntervalS:1, GraceTermS:1}.

## Self-Verification Checklist

- [ ] F7-F10 covered; no scheduler implementation files written
- [ ] Deterministic (no sleeps, no time.Now)
- [ ] go vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/scheduler/scheduler_test.go
2. **Verify command + output:** last 20 lines (expected RED)
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Tests only; coverage matches F7-F10 exactly
- [ ] Fixtures use C1/C2/C3 verbatim signatures
- [ ] Backfill guard is actually asserted (5h-behind-4h case)

Output: APPROVED or specific gaps.

## Notes

- Fake.Finish(pid, code) completes launches; pair with PollOnce to drive terminal states.
- WhyNotScheduled assertions: assert the reason STRING prefix (documented strings: "no_fit", "fenced", "not_before", "depends_on", "blocked_by_lease") - keep strings stable, 02-gates-eta.md consumes them.
