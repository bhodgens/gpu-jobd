# HTTP Server - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> The committed gate tests exist; F11 rows fail RED. Implement Service +
> NewServer so F11 passes UNMODIFIED (F12 CLI rows stay RED - 02-cli.md).
> Do NOT commit. Do NOT use read_file on existing source files. After
> writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** internal/api: Service facade (C4.1), NewServer routes per docs/api.md, serve loop (admit/poll/probe tickers)
- **Dependencies:** 00T validated; branches 01-03 COMPLETE
- **Estimated Context:** 60K
- **Budget:** wall 25m | tool calls 110 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** B

## Goal

Every docs/api.md verb served over /v1/* with JSON I/O; Service methods are the single façade CLI and MCP reuse. Serve loop ticks AdmitOnce/PollOnce (PollIntervalS) and probe refresh.

## Context

- docs/api.md - routes, bodies, status codes, conventions (actor, UTC, snake_case).
- ../orchestrator.md C4.1 - pinned Service signatures (implement exactly).
- Gate internal/api/api_test.go - ground truth.

## Verified Anchors

- plans/v1/04-api/orchestrator.md C4.1 - signatures.
- docs/api.md "### submit" through "### fences" - each verb's route + fields.
- plans/v1/master.md C3 - scheduler methods used by Service.

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
package api
type Service struct { St store.Store; Sched *scheduler.Scheduler }
func NewService(st store.Store, sched *scheduler.Scheduler) *Service
func NewServer(svc *Service, addr string) *http.Server
// all C4.1 methods + types SubmitRequest, JobView
// plus: func (s *Service) ServeLoop(ctx context.Context) error  // tickers
```

### What This Leaf Consumes

- C1 store.Store (CreateJob idempotency, Reorder, SetFence, AddEvent, leases).
- C3 Scheduler: AdmitOnce, PollOnce, Estimate, WhyNotScheduled, RegisterHost.
- C2 transport for cancel (Signal TERM via scheduler - expose scheduler cancel or do it in Service via store RemotePID + transport; choose: Service holds no transport; add scheduler.Cancel(jobID) call -> if missing, implement minimal unexported cancel path in Service via Sched exported method required from C3 - C3 lacks Cancel; ADD scheduler.CancelNeeded? NO: Service.CancelJob: TransitionJob running->canceled via store + transport signal must go through Scheduler. CONTRACT FIX (authored addendum to master, to be ratified at review): scheduler gains `func (s *Scheduler) Cancel(ctx context.Context, jobID int64, actor string) error`. 02-gates-eta or 01-core does NOT implement it; THIS leaf adds it in package scheduler (file internal/scheduler/cancel.go) as an api-adjacent helper - allowed because this leaf's scope is the API; keep it thin: TransitionJob -> Signal TERM -> grace -> KILL via PollOnce machinery.)

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | Service struct + submit path | Create: internal/api/service.go | `go test ./internal/api/ -run 'TestSubmit' -v` | undefined | submit + idempotency GREEN | SubmitJob: validates command non-empty; store.CreateJob (idempotency via store); returns JobView; duplicate flag from idempotency hit |
| T2 | routes | Create: internal/api/server.go | `go test ./internal/api/ -run 'TestSubmit|TestListJobs|TestMove|TestCancel|TestWhy|TestEstimate' -v` | - | F11 T1+T2 GREEN | all docs/api.md routes wired; JSON {"error": msg} on failures with 4xx; actor recorded into events |
| T3 | leases/fences/events/devices/hosts routes | Modify: internal/api/server.go | `go test ./internal/api/ -run 'TestLease|TestFence|TestEvents' -v` | - | F11 T3 GREEN | per docs/api.md; GET /v1/devices includes fenced + foreign pid summary |
| T4 | scheduler.Cancel helper + cancel flow | Create: internal/scheduler/cancel.go | `go test ./internal/scheduler/ -run TestCancel -v` (add TestSchedulerCancel in NEW file scheduler_cancel_test.go if gate lacks it) | - | cancel: queued -> canceled (event); running -> Signal TERM; after GraceTermS a PollOnce observes gone -> canceled with exit none | queued job cancel leaves queue immediately |
| T5 | ServeLoop | Modify: internal/api/service.go | `go build ./internal/api/` | - | compiles; loop calls AdmitOnce+PollOnce per Options.PollIntervalS; ctx cancel stops | not gate-tested (06 e2e exercises it) |

## Self-Verification Checklist

- [ ] F11 GREEN unmodified; F12 RED as expected
- [ ] All routes present with exact paths from docs/api.md
- [ ] Status codes: 200 success, 400 validation, 404 unknown id, 409 state conflict, 500 wrap
- [ ] gofmt + vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** list
2. **Verify command + output:** `go test ./internal/api/ -v` last 25 lines
3. **Deviations:** none / list (MUST include any contract fix applied)

## Review Checklist (For Review Agent)

- [ ] Gate F11 GREEN untouched
- [ ] Route table matches docs/api.md verb-for-verb
- [ ] No business logic in handlers - delegates to Service
- [ ] scheduler.Cancel addition is minimal and documented in Deviations
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- Do not start listening in NewServer; tests use httptest with the handler. NewServer returns *http.Server without calling ListenAndServe.
- Logs endpoint: reads via Service.Logs (offset-based); no SSE in v1.
