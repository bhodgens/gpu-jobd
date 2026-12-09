# E2E over Fake Transport - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> Implement ALL tasks below using TDD. Write the test first, verify RED
> (cmd wiring missing), then implement, verify GREEN. Do NOT commit. Do NOT
> use read_file on existing source files. After writing a file, do NOT
> read it back.

## Meta

- **Parent:** ../../master.md
- **Scope:** cmd/jobd wiring (single binary) + full e2e scenario over store(:memory:)+Fake transport driving the HTTP API
- **Dependencies:** branches 01, 02, 03, 04 COMPLETE; leaf 05 can land in parallel
- **Estimated Context:** 60K
- **Budget:** wall 25m | tool calls 90 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** D

## Goal

`jobd` binary: `serve` (broker + scheduler loop, fake-able via GPUJOBD_TRANSPORT=fake for tests), all client subcommands delegating to internal/cli, `mcp` delegating to internal/mcp.RunStdio. E2E test proves the master Integration Test Plan scenario #4.

## Context

- master.md Integration Test Plan item 4 - the scenario script.
- C6 layout in ../../master.md - cmd/jobd/main.go subcommand table.
- internal/cli.Main, internal/api.NewService/NewServer/ServeLoop, internal/transport.NewFake/NewSSH.

## Verified Anchors

- plans/v1/master.md "## Integration Test Plan" - scenario steps.
- plans/v1/master.md C6 - cmd layout.

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
package main // cmd/jobd
func main()  // dispatch: serve, mcp, then cli.Main passthrough
```
plus e2e test `internal/e2e/e2e_test.go` (package e2e_test).

### What This Leaf Consumes

- C1-C4 verbatim; cli.Main; mcp.RunStdio; transport.NewFake + seams.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | cmd/jobd main dispatch | Create: cmd/jobd/main.go; Test: internal/e2e/wiring_test.go (build-tag free, tests via `go run`-free: exec.Command self-binary is fragile - instead test dispatch via a refactored `run(args) int` in main package? NOT importable. PIN: create cmd/jobd/main.go with `func run(args []string) int` and a thin `main()`; e2e tests import nothing from main; wiring test = `go build ./cmd/jobd` + cli/mcp tests already cover verbs) | `go build ./cmd/jobd && ./cmd/jobd --help` (in test: exec built binary once) | binary missing | help lists all verbs; `jobd serve --help` mentions --addr --db --transport |
| T2 | serve wiring incl. fake transport switch | Modify: cmd/jobd/main.go | `go test ./internal/e2e/ -run TestServeFake -v` | - | serve with GPUJOBD_TRANSPORT=fake + :memory: db + httptest-able addr starts, registers no hosts, ServeLoop runs; SIGTERM/ctx stops cleanly |
| T3 | E2E scenario (master Integration Plan #4) | Create: internal/e2e/e2e_test.go | `go test ./internal/e2e/ -run TestE2EScenario -v` | wiring absent | FULL scenario GREEN: 1 host 2 GPUs; submit 3 jobs (3rd needs 2 GPUs); AdmitOnce admits A,B FIFO not C; Finish A; PollOnce -> C still blocked (needs both GPUs, B holds one); Finish B; PollOnce -> C admits; duration sample recorded; Estimate uses median; not_before future job stays queued; interruptible lease revoked by may_preempt front job |
| T4 | HTTP-through e2e variant | Modify: internal/e2e/e2e_test.go | `go test ./internal/e2e/ -run TestE2EHTTP -v` | - | same scenario driven over NewServer endpoints with httptest (proves C4 layer) |

## Self-Verification Checklist

- [ ] Binary builds; all verbs dispatch
- [ ] TestE2EScenario covers every step in master Integration Plan #4 (checklist inside the test with t.Run per step)
- [ ] No sleeps (drive via explicit AdmitOnce/PollOnce calls + Finish seams where possible; ServeLoop test uses short PollIntervalS=1 + bounded wait with deadline+poll, under 2s)
- [ ] gofmt + vet clean; `go build ./...` whole-repo GREEN

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** cmd/jobd/main.go, internal/e2e/e2e_test.go
2. **Verify command + output:** `go test ./internal/e2e/ -v` last 30 lines
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Scenario steps match master Integration Test Plan #4 one-to-one
- [ ] Fake transport switch is env-driven (GPUJOBD_TRANSPORT) and defaults to ssh
- [ ] Whole repo: `go build ./... && go test ./...` GREEN
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- `jobd serve` default transport ssh; fake is test/dev only - print a warning line when fake is active outside tests.
- DB path flag --db (default ~/.gpu-jobd/state.db); addr --addr (default 127.0.0.1:7677).
