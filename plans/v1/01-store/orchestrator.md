# Store Branch - Implementation Orchestrator

> **For the executing agent:** You are the orchestrator for this branch.
> Dispatch leaf agents, review in-session, track completion. Do NOT
> implement code yourself.

## Meta

- **Role:** Branch
- **Parent:** ../master.md
- **Children:** 3 (1 test-gate leaf + 2 implementation leaves)
- **Scope:** internal/store package: embedded migrations, Open(), full Store implementation over SQLite.

## Goal

Persistent state for the broker: hosts, devices, jobs (FIFO queues, idempotency), leases, fences, events, duration samples. SQLite WAL, CGO-free driver, `Open(":memory:")` for tests. Migration 001 already exists at internal/store/migrations/001_init.sql and was live-verified.

## Architecture

`Open(path)` embeds and applies migrations in order (schema_version in meta). One concrete `sqliteStore` struct implements contract C1 (pinned in ../../master.md Interface Contracts). JSON columns serialize with encoding/json. TransitionJob is a compare-and-set on state (UPDATE ... WHERE state=?) plus optional mutators inside the same transaction.

## Interface Contracts

Contract C1 (full text) lives in ../../master.md - it is the ONLY surface this branch exposes. Leaves consume it verbatim; do not restate or alter signatures.

### C1.1: branch-internal split

- 01-schema-and-migrate.md owns: `Open`, `Migrations`, embedded FS, meta schema_version.
- 02-store.md owns: all other C1 methods on the same `sqliteStore` type created by 01.

02-store.md consumes `Open`/`sqliteStore` from 01 but both leaves merge into one package; 02 dispatches only after 01 is REVIEWED (same package = file-serialization: sequential, group B).

## Child Document Index

| # | Document | Type | Dependencies | Est. Context | Concurrency |
|---|----------|------|-------------|-------------|-------------|
| 00T | 00T-store-tests.md | leaf (test gate) | none | 50K | A |
| 01 | 01-schema-and-migrate.md | leaf | 00T validated | 40K | B |
| 02 | 02-store.md | leaf | 01 | 60K | B (sequential after 01) |

## Dispatch Protocol

Phase 0: dispatch 00T-store-tests.md. Tests only, fail RED for missing-implementation reasons (undefined symbols in package store). Validate in-session against master Test Gate rows F1-F4; commit gate tests with the first impl commit of the package if they cannot compile standalone (missing-symbol RED is acceptable as uncommitted working-tree state during impl - see master Phase 0 note).

Phase 1: dispatch 01-schema-and-migrate.md (group B). Review: `go build ./internal/store/...`, `go vet`, `go test ./internal/store/ -run TestOpen -v`. Commit. Then dispatch 02-store.md. Review against gate tests F2-F4 (must go GREEN without gate-file modification). Commit.

Phase 2: branch integration: `go build ./... && go test ./internal/store/... -v`; report COMPLETE to master.

## Review Checklist

- [ ] All leaf tasks implemented; exact C1 signatures
- [ ] Gate tests F1-F4 GREEN, gate files unmodified
- [ ] No line-number corruption; no debug artifacts
- [ ] gofmt clean; go vet clean

Output: APPROVED or specific gaps with file + line refs.

## Coding Conventions

See ../../master.md Coding Conventions (Go 1.22+, modernc.org/sqlite, wrap errors with %w, unix seconds UTC, table-driven tests, no sleeps).

## Requirement Traceability

| Req | Source | Plan element | Verified by |
|-----|--------|-------------|-------------|
| R1 | "sqlite ... for persistence" | this branch | gate F1-F4 |
| R4 | "re-order queued items" | C1 Reorder | TestReorder |
| R7 | redis | superseded by owner decision | n/a |

## Completion Tracking Table

| Child | Status | Iterations | Review Notes |
|-------|--------|------------|-------------|
| 00T-store-tests.md | PENDING | 0 | |
| 01-schema-and-migrate.md | PENDING | 0 | |
| 02-store.md | PENDING | 0 | |

## Execution Budgets

| Leaf | Wall | Tool calls | Thinking | Gate exceptions |
|------|------|-----------|----------|-----------------|
| 00T-store-tests | 20m | 60 | full | none |
| 01-schema-and-migrate | 15m | 40 | low - embed + Open wiring, contract pinned | none |
| 02-store | 25m | 120 | full | none |

Dispatch policy: children under no-progress watchdog; 00T declares no sweeps.

## Integration Test Plan

`go build ./...` compiles; `go test ./internal/store/... -v` all green including gate tests; `:memory:` open in test setup exercises migrations on every test run.

## Test Gate

Test leaf: 00T-store-tests.md. Matrix rows F1-F4 live in ../../master.md Test Gate. Statuses tracked there; this branch reports to master on validation.

## Frozen Documents

Leaves freeze at dispatch; corrections ride dispatch context as dated addenda.

## Notes

- 001_init.sql exists; do not modify it. If a needed column is missing, report - do not patch schema unilaterally.
- Driver: modernc.org/sqlite. Register driver name "sqlite". Generated columns (device.ext_id) work under modernc; if not, report immediately (BLOCKED to master).
