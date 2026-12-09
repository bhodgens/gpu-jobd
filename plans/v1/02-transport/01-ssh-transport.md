# SSH Transport and Fake - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> The committed gate tests exist and fail RED. Implement interface + SSH +
> Fake so gate rows F5 pass UNMODIFIED (F6 parser rows stay RED until
> 02-probes.md - that is expected). Do NOT commit. Do NOT use read_file on
> existing source files. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** Transport interface, NewSSH (pooled x/crypto/ssh), Launch/Poll/ReadLog/Signal, NewFake scriptable transport
- **Dependencies:** 00T-transport-tests.md committed
- **Estimated Context:** 60K
- **Budget:** wall 25m | tool calls 100 | thinking full
- **Budget exceptions:** live-ssh tests behind GPUJOBD_LIVE_SSH=1, skipped by default (never run in gate)
- **Concurrency Group:** B

## Goal

The transport seam (C2) with two implementations: SSH (real, detached launch + done-marker poll per docs/transport.md) and Fake (in-memory, scriptable, used by scheduler and e2e).

## Context

- docs/transport.md - command shapes and race rules (done-marker BEFORE kill -0; unreachable probe never fails jobs).
- Gate file internal/transport/transport_test.go - expected Fake behavior.
- plans/v1/master.md C2 - exact signatures including NewSSH(Config) and all Fake seam methods.

## Verified Anchors

- docs/transport.md "The four operations" section - command strings.
- docs/transport.md "Race conditions" section - poll order and orphan rule.
- plans/v1/master.md "### C2: transport package" - contract.

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
package transport
// C2 verbatim: HostRef, DeviceReport, DeviceInventory, JobRuntime,
// Transport interface, NewSSH(cfg Config) (*SSH, error), type Config,
// NewFake() *Fake + seam methods SetProbe/FailSignals/Finish/Launched,
// SSH implements Transport.
```

### What This Leaf Consumes

- golang.org/x/crypto/ssh (go.mod has it - orchestrator setup).
- Probe parsing: NOT in this leaf. SSH.Probe should call package-level parser funcs ParseNvidiaSmi/ParseRocmSmiJSON/ParseSysctl - declare them in probe.go as stubs returning an error "not implemented" if 02-probes.md has not landed, or leave Probe returning ErrProbeNotImplemented; gate F5 does not exercise real Probe parsing. Compile requires the parser symbols ONLY if you reference them - simplest: implement Probe in 02-probes.md's leaf file entirely; here make SSH.Probe return an explicit error and let 02-probes.md rewrite it (same package).

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | types + Transport interface | Create: internal/transport/transport.go | `go build ./internal/transport/` | package missing | compiles | C2 types verbatim; compile-time asserts var _ Transport = (*SSH)(nil), (*Fake)(nil) |
| T2 | Fake | Create: internal/transport/fake.go | `go test ./internal/transport/ -run 'TestFake|TestSignal|TestReadLog' -v` | NewFake undefined | F5 T1+T2 rows GREEN | per gate file: pids increase, Finish -> Poll exited+code, Launched records, SetProbe feeds Probe, FailSignals records |
| T3 | SSH pooled connection + Launch/Poll/ReadLog/Signal | Create: internal/transport/ssh.go | `go vet ./internal/transport/ && go build ./internal/transport/` | - | compiles; live tests (env-gated) exercise real path when GPUJOBD_LIVE_SSH=1 | Launch builds `setsid nohup <cmd> >> <log> 2>&1 & echo $!` and parses pid from stdout; Poll: read `<log>.done` first (parse exit=N -> exited), else `kill -0` -> running / gone; Signal maps "TERM"/"KILL"/"USR1" to syscall signals |
| T4 | NewSSH + Config | Modify: internal/transport/ssh.go | `go test ./internal/transport/ -run TestNewSSH -v` (add TestNewSSHDefaults in a NEW file ssh_newssh_test.go, not gate files) | - | defaults applied (StrictHostKey false NOT allowed default true? pin: Config zero-value -> ConnectTimeout 10s, StrictHostKey false), lazy per-host pool map | Given NewSSH(Config{}); When constructed; Then no network dialed; pool created empty |

## Self-Verification Checklist

- [ ] C2 signatures exact; both impls satisfy Transport (compile asserts)
- [ ] F5 gate rows GREEN unmodified; F6 rows still RED (expected, 02-probes.md lands them)
- [ ] Launch/Poll shapes match docs/transport.md exactly
- [ ] No goroutine leaks (pool map + per-host mutex; no unbounded spawn)
- [ ] gofmt + vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** list
2. **Verify command + output:** `go test ./internal/transport/ -run 'TestFake|TestSignal|TestReadLog' -v` last 25 lines
3. **Deviations:** none / list (incl. Probe stub decision)

## Review Checklist (For Review Agent)

- [ ] Gate F5 GREEN; gate files untouched
- [ ] Poll order: done-marker before kill -0 (code inspection)
- [ ] done file parse: `exit=<n>` regex tolerant of trailing newline/whitespace
- [ ] Fake has no network; SSH dial is lazy (nothing connects at NewSSH)
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- Do NOT shell out to the ssh binary; x/crypto/ssh only (master conventions).
- Keepalive: ssh.ClientConfig KeepAliveInterval via goroutine pinging per pooled client; stop on Close.
- Fake.Poll for unknown pid returns Status "gone".
