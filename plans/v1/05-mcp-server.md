# MCP Server - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> Implement ALL tasks below using TDD. Write tests first, verify RED, then
> implement, verify GREEN. Do NOT commit. Do NOT use read_file on existing
> source files. After writing a file, do NOT read it back.

## Meta

- **Parent:** ../../master.md
- **Scope:** internal/mcp: JSON-RPC 2.0 stdio MCP server exposing the 16 tools over the broker HTTP API
- **Dependencies:** branch 04-api COMPLETE (HTTP endpoints exist)
- **Estimated Context:** 60K
- **Budget:** wall 25m | tool calls 100 | thinking full
- **Budget exceptions:** none
- **Concurrency Group:** D

## Goal

Agents talk to the broker as MCP tool calls. One stdio JSON-RPC process; env JOBD_URL (+ optional JOBD_TOKEN). Tools per contract C5: job_submit, job_status, job_list, job_estimate, job_cancel, job_move, job_logs, job_why_not_scheduled, hosts, devices, lease_acquire, lease_release, lease_renew, fence_set, fence_clear, events.

## Context

- docs/api.md - MCP tool list + verbs (tool arguments mirror the HTTP bodies).
- C5 in ../../master.md - tool list, env vars, HTTP transport.
- MCP protocol basics: initialize handshake, tools/list, tools/call; JSON-RPC 2.0 over stdin/stdout lines (LSP-style Content-Length framing is NOT used by MCP stdio - newline-delimited JSON per spec).

## Verified Anchors

- plans/v1/master.md "### C5: MCP tool list" - the 16 tool names (exact strings).
- docs/api.md "## MCP tool list (v1)" - same list; verb semantics.

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
package mcp
func RunStdio(ctx context.Context) error // reads JOBD_URL/JOBD_TOKEN, serves stdin/stdout until ctx done
// + internal test seam:
func newTestServer(baseURL string) *mcpServer // for httptest-free unit tests
```

### What This Leaf Consumes

- HTTP endpoints (docs/api.md) via net/http.
- No store/scheduler imports - HTTP client only.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | JSON-RPC framing + initialize | Create: internal/mcp/mcp.go; Test: internal/mcp/mcp_test.go | `go test ./internal/mcp/ -run TestInitialize -v` | mcp package missing | Given initialize request; Then response has protocolVersion + capabilities.tools; unknown method -> JSON-RPC error -32601 |
| T2 | tools/list | Modify: internal/mcp/mcp.go | `go test ./internal/mcp/ -run TestToolsList -v` | - | all 16 C5 tool names present with inputSchema objects |
| T3 | tools/call roundtrips | Modify: internal/mcp/mcp.go; Test grows | `go test ./internal/mcp/ -run 'TestCallSubmit|TestCallStatus|TestCallEstimate|TestCallWhy|TestCallLease|TestCallFence' -v` | - | job_submit -> POST /v1/jobs mapping arguments->SubmitRequest; job_status -> GET; job_estimate -> estimate JSON text content; job_why_not_scheduled -> reason string; lease_acquire/release/renew; fence_set/clear; job_move; job_cancel; events; hosts; devices; job_logs -> text content with log bytes |
| T4 | RunStdio end-to-end | Modify: internal/mcp/mcp.go | `go test ./internal/mcp/ -run TestStdio -v` | - | Given a pipe pair as stdio against an httptest broker fixture; When initialize+tools/call job_submit written; Then valid JSON-RPC responses readable; ctx cancel exits cleanly |

Test fixture: httptest server implementing minimal /v1 endpoints (static JSON) - no store dependency; mcp_test.go builds it inline.

## Self-Verification Checklist

- [ ] All 16 tools callable; names match C5 exactly
- [ ] JSON-RPC 2.0 error codes on bad requests (-32601 unknown method, -32700 parse error, -32602 invalid params)
- [ ] Newline-delimited JSON framing
- [ ] gofmt + vet clean

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/mcp/mcp.go, internal/mcp/mcp_test.go
2. **Verify command + output:** `go test ./internal/mcp/ -v` last 25 lines
3. **Deviations:** none / list

## Review Checklist (For Review Agent)

- [ ] Tool names exactly the 16 C5 strings (grep master C5 vs tools/list test)
- [ ] Arguments map to HTTP bodies field-for-field (snake_case)
- [ ] No direct store imports
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- Text content results: wrap JSON responses as {"type":"text","text":"<json>"} per MCP.
- Missing JOBD_URL at RunStdio -> error before reading stdin.
