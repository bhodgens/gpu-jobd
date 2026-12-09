# Transport Branch - Implementation Orchestrator

> **For the executing agent:** You are the orchestrator for this branch.
> Dispatch leaf agents, review in-session, track completion. Do NOT
> implement code yourself.

## Meta

- **Role:** Branch
- **Parent:** ../master.md
- **Children:** 3 (1 test-gate leaf + 2 implementation leaves)
- **Scope:** internal/transport package: Transport interface, SSH implementation (pooled connections, detached launch, done-marker poll, signals), output parsers for nvidia-smi/rocm-smi/sysctl, Fake transport for tests.

## Goal

Executor-over-SSH with no resident workers: probe inventory, launch detached, poll completion via done-marker, stream logs, signal processes. Per docs/transport.md. The Fake implementation (contract C2) unblocks scheduler + e2e work without any network.

## Architecture

`Transport` interface (C2). `SSH` struct: one pooled `golang.org/x/crypto/ssh` connection per host (lazy connect, keepalives, mutex per host). Launch = detached `setsid nohup` + done-marker convention (broker chooses log path; done file alongside: `<log>.done` containing `exit=<n>`). Poll = read done-marker first, then `kill -0`. Parsers are pure functions over probe command output (fixture-testable without SSH). `Fake` is in-memory and scriptable; scheduler and e2e tests use it exclusively.

## Interface Contracts

Contract C2 lives in ../../master.md verbatim (HostRef, DeviceReport, DeviceInventory, JobRuntime, Transport, NewSSH+Config, NewFake + Fake test seams). This branch exposes nothing else.

### C2.1: branch-internal split

- 01-ssh-transport.md owns: Transport interface + SSH + NewSSH + Launch/Poll/ReadLog/Signal + NewFake + Fake methods.
- 02-probes.md owns: pure parser functions `ParseNvidiaSmi(out []byte) ([]DeviceReport, error)`, `ParseRocmSmiJSON(out []byte) ([]DeviceReport, error)`, `ParseSysctl(out []byte) (cores int, memMB int64, err error)` and SSH.Probe calling them.

02 depends on 01 (Probe method lives on SSH). Sequential: group B after 01.

## Child Document Index

| # | Document | Type | Dependencies | Est. Context | Concurrency |
|---|----------|------|-------------|-------------|-------------|
| 00T | 00T-transport-tests.md | leaf (test gate) | none | 50K | A |
| 01 | 01-ssh-transport.md | leaf | 00T validated | 60K | B |
| 02 | 02-probes.md | leaf | 01 | 40K | B (sequential after 01) |

## Dispatch Protocol

Phase 0: dispatch 00T-transport-tests.md (tests only, RED on missing symbols). Validate vs master Test Gate F5-F6. Same compile-status handling as the store branch gate (see master Phase 0 note).

Phase 1: dispatch 01 (review: `go test ./internal/transport/ -run 'TestFake|TestLaunch|TestPoll|TestSignal' -v`; live-SSH tests must be skipped without GPUJOBD_LIVE_SSH=1). Commit. Then dispatch 02 (parsers vs fixtures). Commit.

Phase 2: `go build ./... && go test ./internal/transport/... -v`; report COMPLETE to master.

## Review Checklist

- [ ] C2 signatures exact; Fake implements Transport (compile-time assert `var _ Transport = (*Fake)(nil)`)
- [ ] Launch command shape matches docs/transport.md (setsid nohup + echo $!)
- [ ] Poll checks done-marker BEFORE kill -0
- [ ] Live tests skipped by default (testing.Short or env gate)
- [ ] Gate tests F5-F6 GREEN unmodified; gofmt/vet clean

Output: APPROVED or specific gaps.

## Coding Conventions

See ../../master.md (Go 1.22+, %w wraps, table-driven, no sleeps over 1s).

## Requirement Traceability

| Req | Source | Plan element | Verified by |
|-----|--------|-------------|-------------|
| R2 | "executor ... without workers ... ssh" | this branch | F5 gate + docs/transport.md |
| R9 | "agnostic to GPU/CPU/host" | DeviceReport/Inventory | F6 parser fixtures |

## Completion Tracking Table

| Child | Status | Iterations | Review Notes |
|-------|--------|------------|-------------|
| 00T-transport-tests.md | PENDING | 0 | |
| 01-ssh-transport.md | PENDING | 0 | |
| 02-probes.md | PENDING | 0 | |

## Execution Budgets

| Leaf | Wall | Tool calls | Thinking | Gate exceptions |
|------|------|-----------|----------|-----------------|
| 00T-transport-tests | 20m | 60 | full | none |
| 01-ssh-transport | 25m | 100 | full | live-ssh tests behind GPUJOBD_LIVE_SSH=1, skipped by default |
| 02-probes | 15m | 50 | full | none |

Dispatch policy: no-progress watchdog; no declared sweeps.

## Integration Test Plan

`go test ./internal/transport/... -v`: Fake lifecycle (SetProbe -> Probe; Launch -> Finish -> Poll exited with code), parser fixtures GREEN, live tests SKIPPED. `go vet`, `gofmt -l` clean.

## Test Gate

00T-transport-tests.md; matrix rows F5-F6 in ../../master.md Test Gate.

## Frozen Documents

Leaves freeze at dispatch; corrections ride dispatch context as dated addenda.

## Notes

- docs/transport.md is the design reference (launch/poll/signal commands, race handling: done-marker before PID liveness).
- Poll semantics: Status running (pid alive), exited (done-marker present, ExitCode set), gone (no marker, no pid -> orchestrator treats as orphaned).
