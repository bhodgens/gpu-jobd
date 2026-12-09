# Schema and Migrations - Implementation Leaf

> **For the implementing agent:** You are the implementer for this leaf.
> Implement ALL tasks below using TDD. The committed gate tests exist and
> currently fail RED; your job is to make THIS leaf's tests pass without
> modifying gate tests. Do NOT commit. Do NOT use read_file on existing
> source files - explore with search_files or terminal cat. After writing
> a file, do NOT read it back - write once and stop.

## Meta

- **Parent:** ../orchestrator.md
- **Scope:** Open() + embedded migrations + schema_version check (internal/store opening path)
- **Dependencies:** 00T-store-tests.md committed (gate present; full RED expected until 02-store.md lands - this leaf makes only F1 rows pass)
- **Estimated Context:** 40K
- **Budget:** wall 15m | tool calls 40 | thinking low
- **Budget exceptions:** none
- **Concurrency Group:** B

MECHANICAL LEAF: minimal deliberation; do not re-derive pinned contracts.

## Goal

`store.Open(path)` creates the DB, applies embedded migrations in order, records schema_version, and returns a `*sqliteStore` satisfying the C1 interface via embedding a struct whose remaining methods land in 02-store.md.

## Context

- internal/store/migrations/001_init.sql - EXISTS. Embed with go:embed. Do not modify the SQL.
- Contract C1 in ../../master.md - type definitions (Host, Device, Requirements, Job, Lease, Event, Fence) and Open/Migrations signatures.
- go.mod already declares modernc.org/sqlite (orchestrator setup); driver name "sqlite".

## Verified Anchors

- internal/store/migrations/001_init.sql:167-171 - meta table + INSERT schema_version '001'.
- internal/store/migrations/001_init.sql:1-3 - PRAGMA journal_mode=WAL; foreign_keys=ON.

## Interface Contracts (From Parent)

### What This Leaf Exposes

```go
package store
func Open(path string) (Store, error)
func Migrations() []string
// concrete type sqliteStore with methods added by 02-store.md; this leaf
// creates the struct + Open + Migrations + Close.
```

### What This Leaf Consumes

- C1 type definitions - copy field-for-field from master.md C1 (Host, Device, Requirements, Job, Lease, Event, Fence structs).
- internal/store/migrations/001_init.sql - embedded as-is.

## Tasks

| Task ID | Objective | Files | Verify command | RED reason | PASS state | Given/When/Then |
|---------|-----------|-------|----------------|------------|------------|-----------------|
| T1 | package scaffolding + types | Create: internal/store/store.go | `go build ./internal/store/` | package missing | compiles; C1 types defined exactly | Given master C1; When types written; Then field names/types match verbatim |
| T2 | migrations embed + Open | Modify: internal/store/store.go | `go test ./internal/store/ -run 'TestOpenAppliesMigrations|TestSchemaVersion' -v` | Open undefined | F1 gate rows GREEN | Given fresh :memory:; When Open; Then migrations applied (ListHosts returns empty slice), meta schema_version=001, Close() clean |
| T3 | Migrations() accessor | Modify: internal/store/store.go | `go test ./internal/store/ -run TestMigrations -v` (add to gate-adjacent file store_open_test.go, NOT the gate file) | - | returns 1+ SQL strings containing 'CREATE TABLE host' | Given Migrations(); When called; Then len>=1 and strings.Contains "CREATE TABLE host" |

Own-test file: internal/store/store_open_test.go (package store_test) - ONLY for T3 (TestMigrations). Do not touch internal/store/store_test.go (gate file).

Note: gate tests F2-F4 reference methods that 02-store.md implements. `go test ./internal/store/` will still fail to compile until 02-store.md lands. Verify with `-run` filters scoped so this leaf's rows compile: if undefined symbols block compilation of the whole gate file, verify T2 by running a temporary copy of the F1 tests inline in store_open_test.go, then delete the copy; final F1 GREEN is confirmed by the orchestrator after 02-store.md. Report which path you took.

## Self-Verification Checklist

- [ ] internal/store/store.go compiles; types match C1 verbatim
- [ ] go:embed includes migrations/*.sql; 001 applied on Open(":memory:")
- [ ] Gate file store_test.go NOT modified
- [ ] gofmt clean; go vet clean on the package
- [ ] No deviation from C1 signatures

**DO NOT COMMIT.** The orchestrator handles all git operations after review.

## Completion Report Format

1. **Files touched:** internal/store/store.go (+ store_open_test.go if T3 inline path)
2. **Verify command + output:** last 20 lines
3. **Deviations:** none / list (incl. which T2 verification path used)

## Review Checklist (For Review Agent)

- [ ] Types match C1 field-for-field (diff against master.md C1 block)
- [ ] Open applies migrations idempotently (re-Open same file path does not re-run 001 - check schema_version guard)
- [ ] No gate-file modification
- [ ] No debug artifacts

Output: APPROVED or specific gaps.

## Notes

- modernc.org/sqlite: driver name "sqlite", DSN plain file path or ":memory:"; WAL pragma comes from the migration file itself.
- File-backed Open must guard against double-apply: read meta.schema_version first; if >= migration count, skip.
