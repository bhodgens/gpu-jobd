# CLI - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> The committed gate tests exist; F12 rows fail RED. Implement cli.Main so
> F12 passes UNMODIFIED. Do NOT commit. Do NOT use read_file on existing
> source files. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** internal/cli: jobd subcommands over HTTP, --json everywhere
- **Dependencies:** 01-http-server.md REVIEWED
- **Estimated Context:** 50K
- **Budget:** wall 20m | tool calls 80 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** B (sequential after 01)

## Goal

One entry point `cli.Main(args []string) int`: subcommands submit, status, list, estimate, cancel, move, logs, hosts, devices, why, lease, fence, serve, mcp. Human tables by default; --json raw. `serve` and `mcp` delegate (serve: api.Service wiring + ServeLoop; mcp: stub that calls mcp package if present or exits with "not built in this leaf" - cmd wiring is 06/master integration).

## Context

- docs/api.md CLI lines under each verb - flags are pinned there.
- Gate internal/cli/cli_test.go - cli.Main contract + expected outputs.

## Verified Anchors

- docs/api.md each verb's "CLI:" line - exact flags (--gpus, --vram, --est, --tags, --est units like 45m, --json).
- internal/cli/cli_test.go - fixture + exit-code expectations.

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
package cli
func Main(args []string) int // JOBD_URL from env; 0 success, 1 usage, 2 connection error
```

### What This Leaf Consumes

- HTTP API (docs/api.md) - the only backend; no direct store imports.
- api.SubmitRequest JSON shape for submit bodies.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | Main + dispatch + JOBD_URL | Create: internal/cli/cli.go | `go test ./internal/cli/ -run 'TestCLIMain|TestCLISubmit' -v` | cli.Main undefined | GREEN | dispatch by args[0]; JOBD_URL missing -> exit 2 with error to stderr; unknown verb -> exit 1 + usage line |
| T2 | submit flags incl. duration parsing | Modify: internal/cli/cli.go | `go test ./internal/cli/ -run TestCLISubmit -v` | - | GREEN | --queue --gpus --vram(16g|16000mb) --est(45m|2700s) --tags comma --not-before(03:00 local today|RFC3339|unix) --after --may-preempt --priority --idempotency-key --submitter; --json prints raw response |
| T3 | status/list/estimate/why/logs/cancel/move | Modify: internal/cli/cli.go | `go test ./internal/cli/ -run 'TestCLIStatus|TestCLIList|TestCLIMove' -v` | - | GREEN | status <id> [ --json ]; list [--state --queue]; estimate <id>; why <id>; logs <id> [--offset]; cancel <id>; move <id> <position> |
| T4 | hosts/devices/lease/fence verbs | Modify: internal/cli/cli.go | `go test ./internal/cli/ -run 'TestCLIHosts|TestCLILease|TestCLIFence' -v` (new file cli_verbs_test.go if gate lacks rows - allowed, do not modify gate) | - | hosts, devices tables (+--json); lease acquire --devices a,b --tag interruptible --holder; lease release/renew <id>; fence <device...> --reason --until; fence clear <id> |

## Self-Verification Checklist

- [ ] F12 GREEN unmodified
- [ ] Every verb supports --json
- [ ] Duration parsing: 45m, 2700s, 2h all accepted; invalid -> exit 1 usage
- [ ] gofmt + vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/cli/cli.go (+ any test helper file)
2. **Verify command + output:** `go test ./internal/cli/ -v` last 25 lines
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Gate F12 GREEN untouched
- [ ] Flags match docs/api.md CLI lines
- [ ] Human output is readable tables (fixed-width), no JSON leakage without --json
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- Not-before parsing "03:00": interpret in local tz as today-or-tomorrow (next occurrence), document in --help; UTC wire format.
- No external CLI framework; stdlib flag.NewFlagSet per subcommand.
