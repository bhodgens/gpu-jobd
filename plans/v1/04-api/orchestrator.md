# API Branch - Implementation Orchestrator

> **For the executing agent:** You are the orchestrator for this branch.
> Dispatch leaf agents, review in-session, track completion. Do NOT
> implement code yourself.

## Meta

- **Role:** Branch
- **Parent:** ../master.md
- **Children:** 3 (1 test-gate leaf + 2 implementation leaves)
- **Scope:** internal/api (Service facade + HTTP server per docs/api.md) and internal/cli (jobd subcommands over HTTP, --json everywhere).

## Goal

The broker's face: HTTP JSON API (transport of record) and the human CLI. Both call the same Service methods over contract C4; MCP (branch 05) also speaks HTTP to the server.

## Architecture

`Service` struct wraps store.Store + *scheduler.Scheduler; methods mirror docs/api.md verbs (C4). `NewServer(svc, addr)` routes /v1/*. CLI (cobra-free: stdlib flag per subcommand) hits HTTP endpoints; `--json` switches output to raw JSON; `jobd serve` runs the broker + scheduler loop (AdmitOnce/PollOnce ticker + probe ticker).

## Interface Contracts

Contract C4 lives in ../../master.md (Service struct fields, NewService, NewServer). Exact Service method signatures are pinned HERE (single source for both leaves):

### C4.1: Service methods (pinned)

```go
package api

func (s *Service) SubmitJob(req SubmitRequest) (JobView, bool, error) // bool=duplicate
func (s *Service) GetJob(id int64) (*JobView, error)
func (s *Service) ListJobs(state, queue string) ([]JobView, error)
func (s *Service) Estimate(jobID int64) (scheduler.Estimate, error)
func (s *Service) CancelJob(id int64, actor string) error
func (s *Service) Move(jobID, position int64, actor string) error
func (s *Service) Logs(jobID int64, offset int64) ([]byte, int64, error)
func (s *Service) Hosts() ([]store.Host, error)
func (s *Service) Devices() ([]store.Device, error)
func (s *Service) Why(jobID int64) (string, error)
func (s *Service) AcquireLease(holder string, deviceIDs, tags []string) (int64, error)
func (s *Service) ReleaseLease(id int64, to string) error
func (s *Service) RenewLease(id int64) error
func (s *Service) SetFence(deviceIDs []string, reason, actor string, until *int64) (int64, error)
func (s *Service) ClearFence(id int64) error
func (s *Service) Events(entityType string, entityID int64) ([]store.Event, error)

type SubmitRequest struct {
    IdempotencyKey string        `json:"idempotency_key"`
    Queue          string        `json:"queue"`
    Requirements   store.Requirements `json:"requirements"`
    HostPin        string        `json:"host_pin,omitempty"`
    Command        []string      `json:"command"`
    EstDurationS   *int64        `json:"est_duration_s,omitempty"`
    NotBefore      *int64        `json:"not_before,omitempty"`
    DependsOn      *int64        `json:"depends_on,omitempty"`
    MayPreemptTags []string      `json:"may_preempt_tags,omitempty"`
    Priority       string        `json:"priority,omitempty"`
    Submitter      string        `json:"submitter"`
}
type JobView struct { store.Job; Events []store.Event `json:"events,omitempty"` }
```

## Child Document Index

| # | Document | Type | Dependencies | Est. Context | Concurrency |
|---|----------|------|-------------|-------------|-------------|
| 00T | 00T-api-tests.md | leaf (test gate) | none (compiles against C4.1) | 50K | A |
| 01 | 01-http-server.md | leaf | 00T; branches 01-03 COMPLETE | 60K | B |
| 02 | 02-cli.md | leaf | 01 (server running for tests) | 50K | B (sequential) |

## Dispatch Protocol

Phase 0: dispatch 00T-api-tests.md (httptest against NewServer + in-memory fixture). Validate vs F11-F12.

Phase 1: dispatch 01 (F11 GREEN). Review + commit. Dispatch 02 (F12 GREEN). Review + commit.

Phase 2: full suite + gofmt/vet; report COMPLETE to master.

## Review Checklist

- [ ] Routes match docs/api.md exactly (paths, methods, status codes)
- [ ] Idempotent submit returns 200 + duplicate:true
- [ ] CLI flags match docs/api.md CLI lines; --json on every verb
- [ ] Gates F11-F12 GREEN unmodified; gofmt/vet clean

Output: APPROVED or specific gaps.

## Coding Conventions

See ../../master.md. JSON tags snake_case; errors: {"error": "..."} with 4xx/5xx; decode with strict JSON (DisallowUnknownFields off - forward compatible).

## Requirement Traceability

| Req | Source | Plan element | Verified by |
|-----|--------|-------------|-------------|
| R4 | "re-order queued items at request" | Move | F11 |
| R3/R5 | ETA + scheduled runs visible to callers | Estimate, SubmitRequest fields | F11 |

## Completion Tracking Table

| Child | Status | Iterations | Review Notes |
|-------|--------|------------|-------------|
| 00T-api-tests.md | PENDING | 0 | |
| 01-http-server.md | PENDING | 0 | |
| 02-cli.md | PENDING | 0 | |

## Execution Budgets

| Leaf | Wall | Tool calls | Thinking | Gate exceptions |
|------|------|-----------|----------|-----------------|
| 00T-api-tests | 20m | 70 | full | none |
| 01-http-server | 25m | 110 | full | none |
| 02-cli | 20m | 80 | full | none |

Dispatch policy: no-progress watchdog; no declared sweeps.

## Integration Test Plan

`go test ./internal/api/... ./internal/cli/... -v` GREEN; 06 e2e drives the HTTP API end-to-end.

## Test Gate

00T-api-tests.md; rows F11-F12 in ../../master.md Test Gate.

## Frozen Documents

Leaves freeze at dispatch; corrections ride dispatch context as dated addenda.

## Notes

- `jobd serve` main loop (ticker wrapping AdmitOnce/PollOnce + probe) belongs to 01-http-server.md; cmd/jobd wiring to branch 06/master integration.
