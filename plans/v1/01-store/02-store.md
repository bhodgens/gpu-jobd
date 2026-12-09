# Store CRUD and Queries - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> The committed gate tests exist (internal/store/store_test.go) and fail RED
> or fail to compile for missing methods. Implement the remaining C1
> methods so ALL gate tests pass UNMODIFIED. Do NOT commit. Do NOT use
> read_file on existing source files - explore with search_files or
> terminal cat. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** All C1 Store methods except Open/Migrations/Close (hosts, devices, jobs, leases, fences, events, duration samples)
- **Dependencies:** 01-schema-and-migrate.md REVIEWED (sqliteStore + types exist)
- **Estimated Context:** 60K
- **Budget:** wall 25m | tool calls 120 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** B (sequential after 01 - same package files)

## Goal

Every method in contract C1 works over the 001 schema: FIFO job queues with idempotency and CAS transitions, device probe updates, lease lifecycle, fences, the event log, and duration medians.

## Context

- internal/store/store.go - created by 01-schema-and-migrate.md; add methods to the same `sqliteStore` type (new files ok: jobs.go, fleet.go, events.go).
- internal/store/store_test.go - the gate; ground truth for expected behavior. Read it fully before writing code.
- internal/store/migrations/001_init.sql - schema, indexes (idx_job_queue_state for FIFO), CHECK constraints.

## Verified Anchors

- internal/store/store_test.go - full expected behavior per test.
- internal/store/migrations/001_init.sql:39-70 - job table: queued_at + id define FIFO order; idempotency_key UNIQUE (partial index).
- internal/store/migrations/001_init.sql:22-27 - device generated ext_id (host_ref || ':' || device_key).

## Interface Contracts (From Parent)

### What This Leaf Exposes

All remaining C1 methods on *sqliteStore. Signatures exactly:

```go
UpsertHost(h Host) (int64, error)
GetHost(name string) (*Host, error)
ListHosts() ([]Host, error)
SetHostState(name, state string, ts int64) error
UpsertDevice(d Device) (int64, error)
ListDevices() ([]Device, error)
SetDeviceProbe(extID string, vramFreeMB *int64, pidSummary string, ts int64) error
CreateJob(j Job) (int64, error)
GetJob(id int64) (*Job, error)
ListJobs(state, queue string) ([]Job, error)
QueueFront(queue string) ([]Job, error)
Reorder(jobID, position int64, actor string, ts int64) error
TransitionJob(id int64, from, to string, ts int64, mutators ...func(*Job)) error
CreateLease(l Lease) (int64, error)
ReleaseLease(id int64, to string, ts int64) error
ActiveLeases() ([]Lease, error)
SetFence(f Fence) (int64, error)
ClearFence(id int64, ts int64) error
ActiveFences() ([]Fence, error)
AddEvent(e Event) error
EventsFor(entityType string, entityID int64) ([]Event, error)
AddDurationSample(sig string, durS int64, jobID int64, ts int64) error
DurationMedian(sig string) (*float64, error)
```

### What This Leaf Consumes

- C1 types + Open from 01-schema-and-migrate.md (same package).

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | host + device methods | Create: internal/store/fleet.go | `go build ./internal/store/` | methods undefined | compiles | UpsertHost by name; UpsertDevice upserts on (host_id, device_key); SetDeviceProbe updates vram_free_mb, last_seen_pid_summary, last_seen state=ok |
| T2 | job methods incl. CAS + idempotency | Create: internal/store/jobs.go | `go test ./internal/store/ -run 'TestCreateJob|TestQueueFront|TestTransitionJob' -v` | methods undefined | gate rows GREEN | CreateJob: idempotency_key hit returns EXISTING id (and an Idempotent bool? no - exact C1: (int64, error), test asserts same id); QueueFront orders queued_at,id WHERE state='queued' AND queue=?; TransitionJob: UPDATE with WHERE state=from in one tx, mutators applied to field set, rowcount 0 -> error |
| T3 | Reorder + event rows | Modify: internal/store/jobs.go | `go test ./internal/store/ -run TestReorder -v` | - | GREEN | Reorder rewrites queued_at to place job at position within its queue (position 1 = front) and adds job_reordered event with actor+from+to in detail |
| T4 | lease + fence methods | Create: internal/store/leases.go | `go test ./internal/store/ -run 'TestLease|TestFence' -v` | - | GREEN | ReleaseLease sets state+released_at; ActiveLeases WHERE state='held'; SetFence inserts; ClearFence sets state=cleared+cleared_at; ActiveFences WHERE state='active' |
| T5 | events + duration median | Create: internal/store/events.go | `go test ./internal/store/ -run 'TestDuration|TestEvents' -v` | - | GREEN | DurationMedian = median of duration_sample rows for sig (even count: lower-middle or average - match gate test expectation); EventsFor orders by id ASC |

## Self-Verification Checklist

- [ ] `go test ./internal/store/ -v` fully GREEN (F1-F4)
- [ ] Gate file store_test.go unmodified (`git diff --stat internal/store/store_test.go` empty)
- [ ] All C1 methods present with exact signatures
- [ ] JSON columns round-trip (Tags, Requirements, DeviceIDs, MayPreemptTags, Detail)
- [ ] gofmt + go vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** list every created/modified path
2. **Verify command + output:** `go test ./internal/store/ -v` last 25 lines
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Gate tests GREEN unmodified
- [ ] Signatures match C1 exactly (compile = proof)
- [ ] CAS transition is race-safe (single UPDATE ... WHERE state=from, not SELECT-then-UPDATE)
- [ ] Median matches gate expectation for even-length sample sets
- [ ] No debug artifacts, no line-number corruption

Output: APPROVED or specific gaps.

## Notes

- QueueFront must return a copy set safe to iterate while TransitionJob mutates - no shared pointers into driver rows.
- Device ext_id is generated by SQLite; on INSERT provide device_key + host_ref only.
- duration_sample.median: implement per gate test's even-count expectation; if the gate test is ambiguous, report, do not guess silently.
