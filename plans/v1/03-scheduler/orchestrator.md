# Scheduler Branch - Implementation Orchestrator

> **For the executing agent:** You are the orchestrator for this branch.
> Dispatch leaf agents, review in-session, track completion. Do NOT
> implement code yourself.

## Meta

- **Role:** Branch
- **Parent:** ../master.md
- **Children:** 3 (1 test-gate leaf + 2 implementation leaves)
- **Scope:** internal/scheduler package: FIFO admission with fit-check + backfill + fences + exclusivity, gates (not_before, depends_on), interruptible-lease preemption, ETA (position + median projection), poll loop with duration sampling, WhyNotScheduled.

## Goal

The scheduling brain (contract C3). Consumes store (C1) and transport (C2); tests use Fake transport exclusively. All decisions emit store_decision events.

## Architecture

`New(store, transport, Options)` -> Scheduler. `AdmitOnce(now)`: for each queue, walk FIFO order; a job admits when (a) fit: free devices matching Requirements exist (VRAM, tags, host pin, max_concurrent, not fenced, host up), (b) gates pass: now >= not_before, depends_on job terminal, (c) backfill: a later job may pass an earlier blocked job only if it fits AND its estimate (user est or median) implies completion before the blocker's projected start. Admission: TransitionJob queued->admitted with placement mutators, launch via transport, mark running, job_started event. `PollOnce(now)`: poll admitted/running jobs; exited -> record duration_sample + job_ended; gone -> failed (orphaned). Preemption: job at queue front with may_preempt_tags and gates otherwise passing -> for each held interruptible-tagged lease on needed devices: preempt_requested event, grace window, ReleaseLease(revoked), then admit. `Estimate`: position + blockers' remaining estimates + median projection. `WhyNotScheduled`: first failing rule with concrete detail.

## Interface Contracts

Contract C3 lives in ../../master.md verbatim (Options, Scheduler, New, RegisterHost, AdmitOnce, PollOnce, Estimate, WhyNotScheduled, Blocker, Estimate struct).

### C3.1: branch-internal split

- 01-core.md owns: New, RegisterHost, AdmitOnce (fit + FIFO + backfill + fences + max_concurrent), PollOnce (launch/poll/duration sampling).
- 02-gates-eta.md owns: gate checks (not_before, depends_on) inside AdmitOnce order, preemption flow, Estimate, WhyNotScheduled.

02 depends on 01 (same package; extends AdmitOnce control flow). Sequential: group B after 01.

## Child Document Index

| # | Document | Type | Dependencies | Est. Context | Concurrency |
|---|----------|------|-------------|-------------|-------------|
| 00T | 00T-scheduler-tests.md | leaf (test gate) | none | 55K | A |
| 01 | 01-core.md | leaf | 00T validated; branches 01-store + 02-transport COMPLETE | 60K | B |
| 02 | 02-gates-eta.md | leaf | 01 | 60K | B (sequential after 01) |

## Dispatch Protocol

Phase 0: dispatch 00T-scheduler-tests.md (uses store + Fake transport - both exist by then). Validate vs F7-F10.

Phase 1: dispatch 01 (gate F7-F8 rows GREEN, F9-F10 rows may stay RED - expected). Review + commit. Dispatch 02 (F7-F10 all GREEN). Review + commit.

Phase 2: `go test ./internal/scheduler/... -v` full; report COMPLETE to master.

## Review Checklist

- [ ] C3 signatures exact; scheduler imports store + transport ONLY via interfaces
- [ ] Backfill never delays the blocked head job (guard test passes)
- [ ] Every admit/pass decision writes a store_decision event
- [ ] Gates F7-F10 GREEN unmodified; gofmt/vet clean

Output: APPROVED or specific gaps.

## Coding Conventions

See ../../master.md. Time: injectable - Scheduler takes a now func option? NO: AdmitOnce/PollOnce take `now int64` parameter (C3) - tests pass explicit timestamps; no time.Now inside package except defaults when now==0.

## Requirement Traceability

| Req | Source | Plan element | Verified by |
|-----|--------|-------------|-------------|
| R3 | "FIFO queue position + ETA" | 01 + 02 | F7, F10 |
| R5 | "at 3am swap... run benchmark" | 02 gates + preemption | F9 |
| R8 | "job pollers built in" | 01 PollOnce | F7 rows + 06 e2e |
| R9 | "agnostic to GPU/CPU/host" | fit-check over cpu_pool + gpu | F8 |

## Completion Tracking Table

| Child | Status | Iterations | Review Notes |
|-------|--------|------------|-------------|
| 00T-scheduler-tests.md | PENDING | 0 | |
| 01-core.md | PENDING | 0 | |
| 02-gates-eta.md | PENDING | 0 | |

## Execution Budgets

| Leaf | Wall | Tool calls | Thinking | Gate exceptions |
|------|------|-----------|----------|-----------------|
| 00T-scheduler-tests | 25m | 80 | full | none |
| 01-core | 25m | 120 | full | none |
| 02-gates-eta | 25m | 100 | full | none |

Dispatch policy: no-progress watchdog; no declared sweeps.

## Integration Test Plan

`go test ./internal/scheduler/... -v`: all F7-F10 rows GREEN; scenario in 06 e2e passes against the same package APIs.

## Test Gate

00T-scheduler-tests.md; rows F7-F10 in ../../master.md Test Gate.

## Frozen Documents

Leaves freeze at dispatch; corrections ride dispatch context as dated addenda.

## Notes

- Fit-check reads ListDevices + ActiveFences + ActiveLeases + QueueFront; no SQL joins added to store (store contract is fixed).
- Duration estimate for a job: EstDurationS if set, else DurationMedian(signature), else 3600 default (documented in WhyNotScheduled detail when defaulted).
