# Store Test Gate - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> Write TESTS ONLY. Tests must fail RED for missing-implementation reasons
> (undefined symbols in package store). Do NOT write implementation. Do NOT
> commit. Do NOT use read_file on existing source files - explore with
> search_files or terminal cat. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** Full contract test suite for internal/store (gate matrix F1-F4)
- **Dependencies:** none (tests against pinned contract C1)
- **Estimated Context:** 50K
- **Budget:** wall 20m | tool calls 60 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** A

## Goal

Every behavior the Store contract promises, expressed as table-driven tests in `internal/store/store_test.go` (package store_test). These tests are the branch's acceptance gate: 02-store.md is done exactly when these pass unmodified.

## Context

- <repo-root>/internal/store/migrations/001_init.sql - the schema (exists; read-only ground truth for column names).
- Contract C1 in plans/v1/master.md Interface Contracts - the Store interface, struct shapes, and Open() signature. Tests compile against exactly these signatures.

## Verified Anchors

- internal/store/migrations/001_init.sql:1-171 - full schema: host, device (generated ext_id), job (state CHECK includes queued|admitted|running|done|failed|canceled|preempted|timed_out), lease, event, fence, duration_sample, meta.
- plans/v1/master.md "### C1: store package" - contract under test.

## Interface Contracts (From Parent)

### What This Leaf Exposes

Test file `internal/store/store_test.go` (package store_test) covering F1-F4. Helper `newTestStore(t)` = `store.Open(":memory:")` + `t.Cleanup(close)`.

### What This Leaf Consumes

- C1 (master.md) - all signatures verbatim: `store.Open(path string) (Store, error)`, `Store.CreateJob(Job) (int64, error)`, `Store.QueueFront(queue string) ([]Job, error)`, `Store.TransitionJob(id int64, from, to string, ts int64, mutators ...func(*Job)) error`, `Store.Reorder(jobID, position int64, actor string, ts int64) error`, `Store.UpsertDevice(Device) (int64, error)`, `Store.SetDeviceProbe(extID string, vramFreeMB *int64, pidSummary string, ts int64) error`, `Store.CreateLease(Lease) (int64, error)`, `Store.ReleaseLease(id int64, to string, ts int64) error`, `Store.SetFence(Fence) (int64, error)`, `Store.ClearFence(id int64, ts int64) error`, `Store.ActiveFences() ([]Fence, error)`, `Store.AddEvent(Event) error`, `Store.EventsFor(entityType string, entityID int64) ([]Event, error)`, `Store.AddDurationSample(sig string, durS int64, jobID int64, ts int64) error`, `Store.DurationMedian(sig string) (*float64, error)`.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | F1 migration tests | Create: internal/store/store_test.go | `go test ./internal/store/ -run 'TestOpen|TestSchemaVersion' -v` | store.Open undefined | TestOpenAppliesMigrations passes; TestSchemaVersion reads meta schema_version=001 | Given fresh :memory: store; When Open returns; Then all 8 tables exist via ListHosts/ListDevices/ActiveFences returning empty non-error |
| T2 | F2 job CRUD tests | Modify: internal/store/store_test.go | `go test ./internal/store/ -run 'TestCreateJob|TestQueueFront|TestTransitionJob|TestReorder' -v` | CreateJob undefined | all pass | Given store with 3 jobs same queue; When QueueFront; Then FIFO by queued_at then id. Given same idempotency_key twice; When CreateJob; Then same id returned, count stays 1. Given TransitionJob(id,'queued','running'); When called with wrong from-state; Then error returned and state unchanged. Given Reorder(jobB,1); When QueueFront; Then jobB first, event job_reordered recorded |
| T3 | F3 host/device tests | Modify: internal/store/store_test.go | `go test ./internal/store/ -run 'TestUpsert|TestSetDeviceProbe' -v` | UpsertDevice undefined | all pass | Given UpsertHost then two UpsertDevice with same (host,device_key); When ListDevices; Then 1 device with ext_id 'name:gpu0' and updated fields. Given SetDeviceProbe with vramFree=1234,pidSummary; When ListDevices; Then values persisted |
| T4 | F4 lease/fence/event/median tests | Modify: internal/store/store_test.go | `go test ./internal/store/ -run 'TestLease|TestFence|TestDuration' -v` | CreateLease undefined | all pass | Given lease held; When ReleaseLease(revoked); Then ActiveLeases excludes it. Given fence until=nil; When ActiveFences; Then fence listed; ClearFence removes it. Given samples 100,200,300 same sig; When DurationMedian; Then 200.0 |

Write table-driven tests; deterministic fixtures; helper constructors for Job/Lease/Fence structs with all required fields.

## Self-Verification Checklist

- [ ] All F1-F4 behaviors covered by a test
- [ ] Tests compile against C1 signatures exactly (struct literal fields match C1 field names)
- [ ] No implementation written; no store.go created
- [ ] `go vet ./internal/store/` clean on the test file
- [ ] No sleeps; deterministic

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/store/store_test.go
2. **Verify command + output:** last 20 lines of `go test ./internal/store/ -v` (expected: RED, undefined symbols)
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Tests only; no implementation files
- [ ] Coverage matches F1-F4 rows in master Test Gate
- [ ] Signatures match C1 exactly
- [ ] Table-driven, deterministic, no sleeps

Output: APPROVED or specific gaps.

## Notes

- Job struct literals: required non-pointer fields are Queue, Req (Requirements), Command, Submitter, Priority, Signature, MayPreemptTags, DeviceIDs, LogPath, QueuedAt, CreatedAt.
- Do not test unexported behavior; external test package only.
