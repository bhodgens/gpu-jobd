# Probe Parsers - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> The committed gate tests exist; parser rows (F6) fail RED. Implement the
> parsers so F6 passes UNMODIFIED, and wire SSH.Probe to use them. Do NOT
> commit. Do NOT use read_file on existing source files. After writing a
> file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** Pure probe-output parsers + SSH.Probe implementation
- **Dependencies:** 01-ssh-transport.md REVIEWED
- **Estimated Context:** 40K
- **Budget:** wall 15m | tool calls 50 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** B (sequential after 01 - same package)

## Goal

Parse nvidia-smi CSV, rocm-smi JSON, and sysctl output into DeviceReport values; SSH.Probe runs the probe commands over the pooled connection and assembles DeviceInventory.

## Context

- internal/transport/ssh.go - from 01; Probe currently stubbed. Replace the stub.
- internal/transport/probe_test.go - gate fixtures; THE ground truth for parser shapes. Read it fully first.
- docs/transport.md probe section - command strings per runtime.

## Verified Anchors

- internal/transport/probe_test.go - exact fixture strings and expected DeviceReport fields.
- docs/transport.md "probe (inventory)" - commands: nvidia-smi --query-gpu=index,name,memory.total,memory.free --format=csv,noheader,nounits; rocm-smi --showmeminfo vram --json; sysctl hw.ncpu hw.memsize (Linux: /proc equivalents noted in docs).

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
func ParseNvidiaSmi(out []byte) ([]DeviceReport, error)
func ParseRocmSmiJSON(out []byte) ([]DeviceReport, error)
func ParseSysctl(out []byte) (cores int, memMB int64, err error)
// plus (func *SSH) Probe(ctx, h HostRef) (DeviceInventory, error) completed
```

### What This Leaf Consumes

- C2 types (DeviceReport, DeviceInventory) from 01.
- Gate fixtures in internal/transport/probe_test.go.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | ParseNvidiaSmi | Create: internal/transport/probe.go | `go test ./internal/transport/ -run TestParseNvidiaSmi -v` | undefined | GREEN | Given CSV rows; When parse; Then DeviceReports with Key=index, Model=name, Runtime "cuda", VRAM pointers; blank/malformed lines skipped without error (header line tolerated) |
| T2 | ParseRocmSmiJSON | Modify: internal/transport/probe.go | `go test ./internal/transport/ -run TestParseRocmSmi -v` | - | GREEN | Given fixture JSON matching gate fixture; When parse; Then Runtime "rocm" report(s); empty/missing vram -> nil pointers, no panic |
| T3 | ParseSysctl | Modify: internal/transport/probe.go | `go test ./internal/transport/ -run TestParseSysctl -v` | - | GREEN | Given `hw.ncpu: 24\nhw.memsize: 68719476736`; Then cores=24, memMB=65536 |
| T4 | SSH.Probe wiring | Modify: internal/transport/ssh.go | `go test ./internal/transport/ -run 'TestParse|TestFake' -v && go vet ./internal/transport/` | - | GREEN all; Probe runs runtime-appropriate commands, aggregates DeviceInventory{Devices, CPUCores, MemTotalMB}; probe failure returns error (host marked unreachable by caller, not by transport) |

## Self-Verification Checklist

- [ ] F6 gate rows GREEN unmodified; F5 still GREEN
- [ ] Parsers are pure (no I/O) and total (no panic on any input)
- [ ] gofmt + vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/transport/probe.go (+ ssh.go Probe)
2. **Verify command + output:** `go test ./internal/transport/ -v` last 25 lines
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Gate F5+F6 all GREEN; gate files untouched
- [ ] Parser behavior matches fixtures exactly (not docs prose - fixtures win)
- [ ] Probe command strings match docs/transport.md
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- nvidia-smi values are MiB integers; pass through as *int64 pointers.
- The rocm-smi JSON shape must match the gate fixture VERBATIM - if docs and fixture disagree, fixture wins; report the discrepancy in Deviations.
