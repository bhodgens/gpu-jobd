# Scheduler Core - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> The committed gate tests exist and fail RED. Implement core so gate rows
> F7 + F8 pass UNMODIFIED. Rows F9 + F10 stay RED (02-gates-eta.md lands
> them) - but your AdmitOnce structure must already call the gate-check
> hook those rows need. Do NOT commit. Do NOT use read_file on existing
> source files. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** New, RegisterHost, AdmitOnce core (fit/FIFO/backfill/fences/exclusivity), PollOnce (launch/poll/duration sampling)
- **Dependencies:** 00T validated; branches 01-store + 02-transport COMPLETE (C1, C2 exist)
- **Estimated Context:** 60K
- **Budget:** wall 25m | tool calls 120 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** B

## Goal

Admission engine over store+transport interfaces: walk each queue in FIFO order, admit what fits (VRAM, tags, host pin, fences, max_concurrent, free devices), backfill guard, launch via transport, poll to completion with duration sampling.

## Context

- Contract C3 ../../master.md + C1 (store) + C2 (transport). Tests: internal/scheduler/scheduler_test.go (ground truth).
- docs/data-model.md Queue semantics + Constraints sections - backfill rule and fences.

## Verified Anchors

- plans/v1/master.md "### C3: scheduler package" - exact Scheduler API; AdmitOnce/PollOnce take now int64.
- plans/v1/master.md C1 - TransitionJob(id, from, to, ts, mutators ...func(*Job)); QueueFront(queue); ListDevices; ActiveFences; ActiveLeases.
- internal/scheduler/scheduler_test.go - fixture + expected outcomes.

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
package scheduler
// C3: type Options, type Scheduler, New(st store.Store, tp transport.Transport, opts Options) *Scheduler
// RegisterHost(h store.Host) error
// AdmitOnce(ctx context.Context, now int64) ([]int64, error)
// PollOnce(ctx context.Context, now int64) error
// (Estimate/WhyNotScheduled stubs returning an error "not implemented" are
//  acceptable ONLY if gate F10 requires them - F10 lands in 02; provide
//  minimal stubs so the gate file compiles.)
```

### What This Leaf Consumes

- C1 store.Store interface; C2 transport.Transport + DeviceInventory shape.
- Reason strings (stable contract): "no_fit", "fenced", "not_before", "depends_on", "blocked_by_lease" - emitted in store_decision events and WhyNotScheduled.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | types + New + RegisterHost | Create: internal/scheduler/scheduler.go | `go build ./internal/scheduler/` | undefined | compiles; F10 stubs compile the gate file | RegisterHost: SetProbe-driven device upsert (UpsertDevice per DeviceReport + cpu_pool device), SetHostState up |
| T2 | fit-check + admission | Modify: internal/scheduler/scheduler.go | `go test ./internal/scheduler/ -run 'TestAdmitFIFO|TestFitCheck' -v` | - | F7 T1 GREEN | admission: for each queue, walk QueueFront; skip jobs failing fit; admit first passing job by placing on free devices (TransitionJob queued->admitted with HostID+DeviceIDs mutators), transport.Launch, TransitionJob admitted->running, job_admitted + job_started + store_decision events |
| T3 | backfill guard | Modify: internal/scheduler/scheduler.go | `go test ./internal/scheduler/ -run TestBackfill -v` | - | GREEN | later job admits past blocked earlier job only if fits AND estFinish < blocker projected start (est = EstDurationS ?? median ?? 3600) |
| T4 | fences + exclusivity | Modify: internal/scheduler/scheduler.go | `go test ./internal/scheduler/ -run 'TestFence|TestMaxConcurrent' -v` | - | F8 GREEN | fenced devices never placed; device with active non-interruptible lease or max_concurrent reached not placed |
| T5 | PollOnce + duration samples | Modify: internal/scheduler/scheduler.go | `go test ./internal/scheduler/ -run 'TestAdmitFIFO|TestPoll' -v` | - | PollOnce: exited -> done + job_ended + AddDurationSample(signature, ended-started); gone -> failed(orphaned); still-running untouched | Given admitted job + Fake.Finish(pid,0); When PollOnce; Then state done, exit 0, sample recorded |

## Self-Verification Checklist

- [ ] F7+F8 GREEN unmodified; F9+F10 RED as expected (stubs compile)
- [ ] All decisions emit store_decision events with stable reason strings
- [ ] No imports of concrete store/transport types (interfaces only)
- [ ] gofmt + vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** list
2. **Verify command + output:** `go test ./internal/scheduler/ -v` last 25 lines
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Gate F7+F8 GREEN; gate untouched
- [ ] Backfill guard asserted by gate (T3) actually implemented
- [ ] Launch happens AFTER successful state transition (no launched-but-queued jobs)
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- Device accounting is point-in-time from store state (running jobs' DeviceIDs), not live probes - probe data feeds fit only via vram_free_mb at admission decision time.
- LogPath convention: `~/.gpu-jobd/logs/<jobid>.log`; done marker `<log>.done` (transport handles the file, scheduler composes paths).
