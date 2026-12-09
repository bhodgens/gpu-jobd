# Transport Test Gate - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> Write TESTS ONLY. Tests must fail RED for missing-implementation reasons.
> Do NOT write implementation. Do NOT commit. Do NOT use read_file on
> existing source files. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** Contract test suite for internal/transport (gate rows F5-F6)
- **Dependencies:** none (tests against pinned contract C2)
- **Estimated Context:** 50K
- **Budget:** wall 20m | tool calls 60 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** A

## Goal

Tests in `internal/transport/transport_test.go` (package transport_test) covering Fake lifecycle, SSH command shapes (as buildable strings, no network), signal mapping, and parser fixtures. Plus a live-SSH test file `internal/transport/live_ssh_test.go` gated behind `GPUJOBD_LIVE_SSH=1` (skipped by default).

## Context

- Contract C2 in ../../master.md - Transport interface, NewSSH(Config), NewFake + seam methods.
- docs/transport.md - exact command shapes: launch `setsid nohup <cmd> >> <log> 2>&1 & echo $!`; poll done-marker (`<log>.done` containing `exit=<n>`) before `kill -0`; signals TERM/KILL/USR1.

## Verified Anchors

- docs/transport.md "The four operations" - command shapes under test.
- plans/v1/master.md "### C2: transport package" - contract under test.

## Interface Contracts (From Parent)

### What This Leaf Exposes

`internal/transport/transport_test.go` (F5 rows) and `internal/transport/probe_test.go` (F6 rows: fixture files inline as Go string constants) + `internal/transport/live_ssh_test.go` (env-gated).

### What This Leaf Consumes

- C2 verbatim: `transport.NewFake()`, `f.SetProbe(name, inv, err)`, `f.Finish(pid, code)`, `f.Launched(host)`, `transport.HostRef{...}`, `transport.DeviceInventory{...}`, `transport.JobRuntime{...}`, parser names from C2.1: `transport.ParseNvidiaSmi`, `transport.ParseRocmSmiJSON`, `transport.ParseSysctl`.
- For SSH command shapes: tests may assert against an exported pure helper if 01 provides one; otherwise test the Fake path + assert shape via string constants copied from docs/transport.md into the test as the expected values of `sshLaunchCommand(cmd, logPath)` if such helper exists - prefer testing through exported API only; SKIP assertions on unexported internals and note that in the report.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | F5 Fake lifecycle | Create: internal/transport/transport_test.go | `go test ./internal/transport/ -run 'TestFake' -v` | NewFake undefined | Given Fake; When Launch then Finish(pid,7); Then Poll returns Status "exited", ExitCode 7; Launch returns increasing pids; Launched(host) records commands; SetProbe feeds Probe; Fake satisfies Transport (compile-time var _ Transport) |
| T2 | F5 signal + log tests | Modify: internal/transport/transport_test.go | `go test ./internal/transport/ -run 'TestSignal|TestReadLog' -v` | - | GREEN | Given FailSignals(host); When Signal; Then no error, recorded not executed. ReadLog returns bytes + new offset |
| T3 | F6 parser fixtures | Create: internal/transport/probe_test.go | `go test ./internal/transport/ -run 'TestParse' -v` | ParseNvidiaSmi undefined | GREEN | Given real nvidia-smi CSV snippet (2 GPUs: V100 32768/30000, RTX 3060 12288/11000); ParseNvidiaSmi -> 2 DeviceReports. Given rocm-smi --json snippet; ParseRocmSmiJSON -> 1 report. Given sysctl output; ParseSysctl -> cores + memMB |
| T4 | live-ssh gate file | Create: internal/transport/live_ssh_test.go | `go test ./internal/transport/ -run TestLiveSSH -v` (expect SKIP) | - | SKIPPED without GPUJOBD_LIVE_SSH=1; when set: Probe against $GPUJOBD_LIVE_SSH_HOST, Launch `echo hi`, Poll exited 0 | t.Skip unless env set |

Parser fixtures: use realistic output shapes documented in docs/transport.md probe section; include a malformed-line case asserting graceful error or skip, not panic.

## Self-Verification Checklist

- [ ] F5-F6 rows covered; no implementation files written
- [ ] Live tests skip by default
- [ ] go vet clean; deterministic; no sleeps

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/transport/{transport_test.go, probe_test.go, live_ssh_test.go}
2. **Verify command + output:** last 20 lines (expected RED: undefined symbols)
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Tests only; fixtures realistic (matching docs/transport.md probe command output formats)
- [ ] No assertions on unexported internals (or explicitly noted)
- [ ] Coverage matches F5-F6

Output: APPROVED or specific gaps.

## Notes

- nvidia-smi CSV: `index, name, memory.total [MiB], memory.free [MiB]` with `--format=csv,noheader,nounits` -> `0, Tesla V100-SXM2, 32768, 30000`.
- rocm-smi --showmeminfo vram --json: keys vary by version; fixture uses a representative modern shape; parser spec (02-probes.md) must match the SAME fixture - contract via fixture, not prose.
