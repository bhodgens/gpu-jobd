# API Test Gate - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> Write TESTS ONLY. Tests must fail RED for missing-implementation reasons.
> Do NOT write implementation. Do NOT commit. Do NOT use read_file on
> existing source files. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** Contract test suite for internal/api + internal/cli (gate rows F11-F12)
- **Dependencies:** branches 01-store, 02-transport, 03-scheduler COMPLETE. If not, STOP and report BLOCKED.
- **Estimated Context:** 50K
- **Budget:** wall 20m | tool calls 70 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** A

## Goal

Tests in `internal/api/api_test.go` (package api_test) driving NewServer via httptest + a fixture store/Fake-transport/scheduler, and `internal/cli/cli_test.go` (package cli_test) driving CLI Run functions against httptest servers.

## Context

- C4 + C4.1 in ../orchestrator.md - Service + SubmitRequest + JobView shapes (pinned signatures).
- docs/api.md - routes, verbs, response fields (the behavioral spec).

## Verified Anchors

- plans/v1/04-api/orchestrator.md "### C4.1: Service methods (pinned)" - signatures.
- docs/api.md "## Verbs" - endpoints + JSON bodies; Conventions section (snake_case, actor recording).

## Interface Contracts (From Parent)

### What This Leaf Exposes

- internal/api/api_test.go: `newAPIFixture(t)` returning (svc, ts *httptest.Server) with :memory: store + NewFake + registered host 'h1' (1x 32GB GPU).
- internal/cli/cli_test.go: fixture pointing CLI at httptest server URL.

### What This Leaf Consumes

- C4.1: api.NewService(st, sched), api.NewServer(svc, addr), api.SubmitRequest fields.
- C3: scheduler.New(st, tp, opts), RegisterHost.
- C2: transport.NewFake, SetProbe, Finish.
- C1: store.Open(":memory:"), CreateJob, SetFence.
- CLI contract: package cli exposes `Run(args []string, env CliEnv) (output string, exitCode int, err error)` style entry point? NOT pinned - cli_test may instead exec the built binary via `go run` is too slow; REQUIRE 02-cli.md to expose `func Main(args []string) int` and tests call it with JOBD_URL env var set via os.Setenv. Tests for 00T assert against `cli.Main(args)` - pin: cli.Main(args []string) int with JOBD_URL from env.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | F11 submit + idempotency + list/status | Create: internal/api/api_test.go | `go test ./internal/api/ -run 'TestSubmit|TestListJobs' -v` | api.NewService undefined | GREEN | POST /v1/jobs valid body -> 200 + id; same idempotency_key again -> 200 duplicate:true same id; GET /v1/jobs/{id} -> JobView JSON with snake_case fields; GET /v1/jobs?state=queued -> list |
| T2 | F11 move/cancel/why/estimate endpoints | Modify: internal/api/api_test.go | `go test ./internal/api/ -run 'TestMove|TestCancel|TestWhy|TestEstimate' -v` | - | GREEN | POST /v1/jobs/{id}/move {"position":1} -> 200, reorder event; POST cancel on running job -> Fake sees signal; GET /v1/jobs/{id}/why -> {"reason": ...}; GET estimate -> position/blockers JSON |
| T3 | F11 leases/fences/events endpoints | Modify: internal/api/api_test.go | `go test ./internal/api/ -run 'TestLease|TestFence|TestEvents' -v` | - | GREEN | POST /v1/leases -> id; release -> 200; GET /v1/devices shows fenced flag after POST /v1/fences; GET /v1/jobs/{id} includes events after actions |
| T4 | F12 CLI verbs + --json | Create: internal/cli/cli_test.go | `go test ./internal/cli/ -run 'TestCLI' -v` | cli.Main undefined | GREEN | cli.Main(["submit","--queue","gpu","--json","--","true"]) exit 0 prints JSON with id; cli.Main(["status","1","--json"]) prints job JSON; unknown verb -> exit != 0; JOBD_URL unset -> exit != 0 with error text |

## Self-Verification Checklist

- [ ] F11-F12 covered; no implementation files written
- [ ] All JSON assertions check snake_case field names
- [ ] Deterministic; no sleeps
- [ ] go vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/api/api_test.go, internal/cli/cli_test.go
2. **Verify command + output:** last 20 lines (expected RED)
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Tests only; routes match docs/api.md exactly
- [ ] cli.Main contract pinned and used (exec-free tests)
- [ ] Coverage matches F11-F12

Output: APPROVED or specific gaps.

## Notes

- Test host registration needs transport Fake Probe: fixture must SetProbe BEFORE RegisterHost (scheduler pulls inventory on register).
