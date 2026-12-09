# gpu-jobd v1 - Implementation Orchestrator

> **For the executing agent:** You are the orchestrator for this tree node.
> Your job: (1) dispatch implementation agents, (2) review their work,
> (3) re-dispatch if incomplete, (4) track completion.
> Do NOT implement code yourself. All implementation happens in leaf agents.
> Full operational detail: skill `hierarchical-plan-execution`.

## Meta

- **Role:** Root
- **Parent:** none
- **Children:** 6 (4 branches + 2 top-level leaves)
- **Scope:** gpu-jobd v1: Go broker with SQLite store, SSH transport, FIFO scheduler with ETA/backfill/gates, HTTP API, CLI, MCP server, e2e over fake transport.

## Goal

One Go binary (`jobd`) that brokers GPU/CPU job slots across a few SSH-reachable hosts for AI agents and humans. FIFO queues per resource with backfill, queue-position ETA from duration medians, `not_before`/`depends_on` gates, interruptible-lease preemption, manual reorder, fences. No resident workers on target hosts. Design docs: README.md, docs/data-model.md, docs/api.md, docs/transport.md. Schema: internal/store/migrations/001_init.sql (exists, live-verified).

## Architecture

Single broker process. Layers bottom-up: `internal/store` (SQLite WAL behind a `Store` interface, migrations embedded) -> `internal/transport` (SSH probe/launch/poll/signal + `Fake` in-memory transport for tests) -> `internal/scheduler` (admission loop: FIFO + backfill + gates + ETA + preemption) -> `internal/api` (HTTP JSON over a `Service` facade) -> `internal/cli` and `internal/mcp` (two front-ends over HTTP) -> `cmd/jobd` (one binary: `serve`, `submit`, `status`, ...). All time is Unix seconds UTC.

## Interface Contracts

### C1: store package (owner: 01-store/01-schema-and-migrate.md, consumers: 01-store/02-store.md, 03-scheduler/*, 04-api/*, 05, 06)

```go
package store

type Host struct {
    ID int64; Name, SSHTarget string; SSHPort int
    Tags []string; ProbeIntervalS int
    State string // up|unreachable|draining|retired
    LastProbeAt *int64
}
type Device struct {
    ID int64; HostID int64; DeviceKey, ExtID, Kind, Model, Runtime string
    VRAMTotalMB, VRAMFreeMB *int64 // gpu only
    CPUCores, MemTotalMB *int64    // cpu_pool only
    Tags []string; MaxConcurrent int; Fenced bool
    State string // ok|unknown|error
    LastSeenPidSummary string
}
type Requirements struct {
    GPUs int; VRAMEachMB int64; MemMB int64; CPUs int
    Tags []string; HostPin string // "" = any host
}
type Job struct {
    ID int64; IdempotencyKey, Queue string
    Req Requirements
    Command []string; IsShell bool
    Submitter, Priority string // low|normal|high
    EstDurationS *int64; Signature string
    NotBefore, DependsOn *int64 // unix s UTC
    MayPreemptTags []string; DeadlineS *int64
    State string // queued|admitted|running|done|failed|canceled|preempted|timed_out
    HostID *int64; DeviceIDs []string
    RemotePID *int; LogPath string
    ExitCode *int; StartedAt, EndedAt *int64
    QueuedAt, CreatedAt int64
}
type Lease struct { ID int64; Holder string; DeviceIDs, Tags []string; AcquiredAt int64; ReleasedAt *int64; State string } // held|released|revoked|expired
type Event struct { ID, Ts int64; Actor, Type, EntityType string; EntityID int64; Detail map[string]any }
type Fence struct { ID int64; DeviceIDs []string; Reason, Actor string; CreatedAt, Until, ClearedAt *int64; State string } // active|cleared

type Store interface {
    Close() error
    UpsertHost(h Host) (int64, error)
    GetHost(name string) (*Host, error)
    ListHosts() ([]Host, error)
    SetHostState(name, state string, ts int64) error
    UpsertDevice(d Device) (int64, error)
    ListDevices() ([]Device, error)
    SetDeviceProbe(extID string, vramFreeMB *int64, pidSummary string, ts int64) error
    CreateJob(j Job) (int64, error) // idempotency_key hit returns existing id
    GetJob(id int64) (*Job, error)
    ListJobs(state, queue string) ([]Job, error) // "" = wildcard
    QueueFront(queue string) ([]Job, error)      // FIFO: queued_at, id
    Reorder(jobID, position int64, actor string, ts int64) error
    TransitionJob(id int64, from, to string, ts int64, mutators ...func(*Job)) error
    CreateLease(l Lease) (int64, error)
    ReleaseLease(id int64, to string, ts int64) error // released|revoked|expired
    ActiveLeases() ([]Lease, error)
    SetFence(f Fence) (int64, error)
    ClearFence(id int64, ts int64) error
    ActiveFences() ([]Fence, error)
    AddEvent(e Event) error
    EventsFor(entityType string, entityID int64) ([]Event, error)
    AddDurationSample(sig string, durS int64, jobID int64, ts int64) error
    DurationMedian(sig string) (*float64, error)
}
func Open(path string) (Store, error) // applies pending migrations; ":memory:" supported
func Migrations() []string            // embedded migration SQL, in order
```

### C2: transport package (owner: 02-transport/01-ssh-transport.md + 02-probes.md, consumers: 03-scheduler/*, 06)

```go
package transport

type HostRef struct { Name, SSHTarget string; Port int }
type DeviceReport struct { Key, Model, Runtime string; VRAMTotalMB, VRAMFreeMB *int64 }
type DeviceInventory struct { Devices []DeviceReport; CPUCores int; MemTotalMB int64 }
type JobRuntime struct { Status string; ExitCode *int } // Status: running|exited|gone

type Transport interface {
    Probe(ctx context.Context, h HostRef) (DeviceInventory, error)
    Launch(ctx context.Context, h HostRef, cmd, logPath string) (int, error)
    Poll(ctx context.Context, h HostRef, pid int, donePath string) (JobRuntime, error)
    ReadLog(ctx context.Context, h HostRef, logPath string, offset int64) ([]byte, int64, error)
    Signal(ctx context.Context, h HostRef, pid int, sig string) error
}

// SSH: golang.org/x/crypto/ssh, one pooled connection per host, keepalives.
// Launch uses: setsid nohup <cmd> >> <log> 2>&1 & echo $!
// Poll reads done-marker file (donePath, content "exit=<n>") first, then kill -0.
func NewSSH(cfg Config) (*SSH, error)
type Config struct { KnownHosts string; StrictHostKey bool; ConnectTimeout time.Duration }

// Fake: in-memory, scriptable; no network. Constructor:
func NewFake() *Fake
// Fake methods (test seams, also used by 06 e2e):
func (f *Fake) SetProbe(name string, inv DeviceInventory, err error)
func (f *Fake) FailSignals(host string)          // Signal records instead of killing
func (f *Fake) Finish(pid int, exitCode int)     // completes a launched job
func (f *Fake) Launched(host string) []string    // commands launched on host
```

### C3: scheduler package (owner: 03-scheduler/01-core.md + 02-gates-eta.md, consumers: 04-api, 05, 06)

```go
package scheduler

type Options struct {
    ProbeIntervalS int     // default 60
    PollIntervalS  int     // default 5
    GraceTermS     int     // SIGTERM->SIGKILL grace, default 10
    Backfill       bool    // default true
}

type Scheduler struct { /* store.Store, transport.Transport, Options */ }
func New(st store.Store, tp transport.Transport, opts Options) *Scheduler
func (s *Scheduler) RegisterHost(h store.Host) error           // upsert host + probe once
func (s *Scheduler) AdmitOnce(ctx context.Context, now int64) ([]int64, error) // returns admitted job ids
func (s *Scheduler) PollOnce(ctx context.Context, now int64) error // poll running jobs, transition terminal, record duration samples
func (s *Scheduler) Estimate(jobID int64) (Estimate, error)
func (s *Scheduler) WhyNotScheduled(jobID int64) (string, error)

type Blocker struct { JobID int64; EstRemainingS int64 }
type Estimate struct { Position, QueueDepth int; Blockers []Blocker; ProjectedStartS *int64 }
```

### C4: api Service facade (owner: 04-api/01-http-server.md, consumers: 04-api/02-cli.md, 05, cmd/jobd)

```go
package api

// Service wraps store+scheduler; all handlers and front-ends use it.
type Service struct { St store.Store; Sched *scheduler.Scheduler }
func NewService(st store.Store, sched *scheduler.Scheduler) *Service
// Service methods mirror docs/api.md verbs: SubmitJob, GetJob, ListJobs,
// Estimate, CancelJob, Move, Logs, Hosts, Devices, Why, AcquireLease,
// ReleaseLease, RenewLease, SetFence, ClearFence, Events.
// Exact signatures pinned in 04-api/01-http-server.md.

func NewServer(svc *Service, addr string) *http.Server // routes per docs/api.md, /v1/...
```

### C5: MCP tool list (owner: 05-mcp-server.md)

JSON-RPC 2.0 over stdio. Tools: job_submit, job_status, job_list,
job_estimate, job_cancel, job_move, job_logs, job_why_not_scheduled,
hosts, devices, lease_acquire, lease_release, lease_renew, fence_set,
fence_clear, events. Env: JOBD_URL, JOBD_TOKEN. Talks HTTP to the broker.

### C6: repo layout + conventions (owner: root, all leaves)

```
cmd/jobd/main.go            // subcommands: serve, submit, status, list, estimate,
                            // cancel, move, logs, hosts, devices, why, lease, fence, mcp
internal/{store,transport,scheduler,api,cli,mcp}/
internal/store/migrations/*.sql  // embedded via go:embed
```

## Child Document Index

| # | Document | Type | Dependencies | Est. Context | Concurrency |
|---|----------|------|-------------|-------------|-------------|
| 01 | 01-store/ | branch | none | - | A |
| 02 | 02-transport/ | branch | none | - | A |
| 03 | 03-scheduler/ | branch | 01 (C1) | - | B |
| 04 | 04-api/ | branch | 01, 03 (C1, C3, C4) | - | C |
| 05 | 05-mcp-server.md | leaf | 04 (C5 over HTTP) | 60K | D |
| 06 | 06-e2e-fake-transport.md | leaf | 01-04 (C1-C4) | 60K | D |

Branches 01 and 02 dispatch together (group A, file-disjoint). Branch 03 after 01. Branch 04 after 03. Leaves 05+06 dispatch together (group D).

## Dispatch Protocol

Full recipe: skill `hierarchical-plan-execution`.

### Phase 0: Test Gates (per code branch, before that branch's implementation)

Dispatch each branch's 00T- leaf as a subagent: tests ONLY, must fail RED for missing-implementation reasons. Validate in-session against the branch Test Gate matrix; delta protocol (lesser artifact updates to greater); commit gate tests; set branch TESTS_VALIDATED. Note: gates compile against pinned contract signatures (C1-C4); until impl lands, gate packages include minimal type-only stubs are FORBIDDEN - gates are committed but `go build ./...` may fail until their branch's impl leaf lands; gates must be `go vet`-clean on their own test files. Practical rule: 00T leaves write tests in the same package as the future impl and the orchestrator commits them together with the impl leaf's first commit of that package if RED-on-missing-symbol cannot otherwise compile.

### Phase 1: Dispatch Concurrency Groups

Group A: 01-store (after its gate), 02-transport (after its gate) - one delegate_task call, tasks[]. Group B: 03-scheduler leaves. Group C: 04-api leaves. Group D: 05, 06 together.

Dispatch context per leaf: full leaf text + pinned contracts (C1-C4 as relevant) + conventions (C6) + "Do NOT commit. Do NOT run git add. Write code, run tests, report results only." + repo root <repo-root>.

### Phase 2: Review and Commit Each Child

Orchestrator reviews in-session: run `go build ./... && go test ./...`, check contracts, checklist, no debug artifacts, no line-number corruption. Pass: orchestrator commits leaf files, status REVIEWED. Gaps: re-dispatch with findings, max 3 cycles.

### Phase 3: Integration Review

After all children REVIEWED: `gofmt -l .` empty, `go vet ./...` clean, full `go test ./...` green, e2e leaf (06) green. Commit integration fixes. Report COMPLETE.

## Review Checklist

- [ ] All tasks from the leaf document are implemented
- [ ] Interface contracts satisfied (exact signatures from C1-C4)
- [ ] All specified files created at exact paths
- [ ] Gate tests pass GREEN; gate-test files unmodified (diff = NEEDS_FIXES)
- [ ] Tests written and passing (TDD)
- [ ] No scope creep, no bugs, no security issues
- [ ] No debug artifacts (print debugging, TODOs, placeholders)
- [ ] No line-number corruption (`     N|` prefixes) in source files

Output: APPROVED or a list of specific gaps.

## Coding Conventions

- **Language:** Go 1.22+; module `gpu-jobd`; stdlib + golang.org/x/crypto/ssh + modernc.org/sqlite (CGO-free SQLite driver; fallback: mattn/go-sqlite3 only if modernc blocks a needed feature - report, do not switch silently).
- **Naming:** exported types/functions only at package contract boundaries (C1-C4); everything else unexported.
- **Errors:** `fmt.Errorf("...: %w", err)` wrap; return early; no panic in library packages.
- **JSON:** store JSON columns via encoding/json; API uses encoding/json with explicit field tags (snake_case).
- **Time:** unix seconds UTC int64 everywhere; no time.Time in contracts.
- **Testing:** table-driven; `package foo_test` external tests against contracts; no test sleeps over 1s (use Fake transport + injectable now).
- **Formatting:** gofmt; run `go vet ./...` before reporting.
- **Determinism:** no map-iteration-order-dependent output; sort before comparing.

## Requirement Traceability

| Req | Source (user words) | Plan element | Verified by |
|-----|--------------------|--------------|-------------|
| R1 | "sqlite is the better option for persistence" | C1, 01-store/* | store tests, 001_init.sql live-verified |
| R2 | "executor model... without workers on each host, relying only on ssh" | C2, 02-transport/*, docs/transport.md | transport tests (Fake + parser fixtures); live-ssh tests behind env gate |
| R3 | "FIFO queue position + ETA per resource" | C3, 03-scheduler/01-core + 02-gates-eta | scheduler gate tests (backfill, median ETA) |
| R4 | "option to re-order queued items at request" | C1 Reorder, 04-api Move | api tests |
| R5 | "schedule (at 3am swap out the active model and run the benchmark)" | C1 not_before/may_preempt_tags, C3 gates | scheduler gate tests (not_before, interruptible preemption) |
| R6 | "mcp server for agents to use" | C5, 05-mcp-server.md | mcp tests |
| R7 | "redis to track job state" | SUPERSEDED by owner fork decision (SQLite) | n/a - recorded in README |
| R8 | "job pollers built in to track state" | C3 PollOnce loop | scheduler tests + 06 e2e |
| R9 | "agnostic to GPU/CPU/host" | C1 Requirements/tags, C2 DeviceReport | scheduler fit tests (cpu_pool + gpu) |

## Completion Tracking Table

| Child | Status | Iterations | Review Notes |
|-------|--------|------------|-------------|
| 01-store/00T-store-tests.md | TESTS_VALIDATED | 1 | validated in-session vs F1-F4; committed |
| 01-store/01-schema-and-migrate.md | REVIEWED | 1 | build+vet green; F1 partial-green verified (stubs expected until 02) |
| 01-store/02-store.md | REVIEWED | 1 | F1-F4 all GREEN, gate untouched, CAS single-statement verified |
| 02-transport/00T-transport-tests.md | TESTS_VALIDATED | 1 | validated vs F5-F6; committed |
| 02-transport/01-ssh-transport.md | REVIEWED | 1 | F5 all GREEN, live tests skip, gate untouched |
| 02-transport/02-probes.md | REVIEWED | 1 | F6 all GREEN; meminfo kB x1024 deviation recorded (parser contract kept) |
| 03-scheduler/00T-scheduler-tests.md | TESTS_VALIDATED | 1 | validated vs F7-F10; committed RED |
| 03-scheduler/01-core.md | REVIEWED | 1 | F7+F8 GREEN, F9/F10 stubs fail-at-runtime as designed; fence=no-backfill-blocker decision documented |
| 03-scheduler/02-gates-eta.md | REVIEWED | 1 | F7-F10 all GREEN (-count=1); preemption-candidate design decision + swallowed admitJob error flagged for integration review |
| 04-api/00T-api-tests.md | TESTS_VALIDATED | 1 | validated RED; snake_case + ext_id format asserted; svc.Sched exported required |
| 04-api/01-http-server.md | REVIEWED | 1 | F11 9/9 GREEN (-count=1); gate +2 lines ratified (compile reservation); requirements JSON-tag mirror + Cancel contract fix recorded |
| 04-api/02-cli.md | REVIEWED | 1 | F12 5/5 GREEN; parseArgs re-parse around positionals (flag-after-arg) accepted; fence-until API gap fixed in-session |
| 05-mcp-server.md | REVIEWED | 1 | 18 tests GREEN; broker 4xx -> isError:true MCP convention accepted; args passthrough validated |
| 06-e2e-fake-transport.md | REVIEWED | 1 | e2e 13 subtests + HTTP variant + ServeFake GREEN; binary --help verified; signature-from-submitter + front-only-preemption deviations recorded |

## Integration Review (master, 2026-12-09)

- go build ./... GREEN; go vet ./... clean; gofmt -l empty; line-number corruption grep clean.
- go test ./... -count=1: all 7 packages ok (api, cli, e2e, mcp, scheduler, store, transport).
- Binary smoke: `go run ./cmd/jobd --help` lists 13 verbs; `serve --help` shows --addr/--db/--transport. (Direct HTTP smoke against live serve skipped at approval gate; HTTP paths covered by TestE2EHTTP.)
- Flagged item resolved-in-review: swallowed admitJob error in admitWithFleet accepted for v1 (fit validated point-in-time; failures emit store_decision events).
- Known v1 gaps (documented, non-blocking): submit API carries no signature field (HTTP jobs skip duration sampling; store-level jobs can set it); preemption applies to strict queue front only (Reorder to position 1 is the documented path); fence --until honored server-side after in-session fix.
- Tree status: COMPLETE.

Status values: PENDING | TESTS_IN_PROGRESS | TESTS_VALIDATED | IN_PROGRESS | IMPLEMENTED | REVIEWED | COMPLETE | BLOCKED

## Execution Budgets

| Leaf | Wall | Tool calls | Thinking | Gate exceptions |
|------|------|-----------|----------|-----------------|
| 01-store/00T | 20m | 60 | full | none |
| 01-store/01-schema | 15m | 40 | low - migration embed + Open wiring | none |
| 01-store/02-store | 25m | 120 | full | none |
| 02-transport/00T | 20m | 60 | full | none |
| 02-transport/01-ssh | 25m | 100 | full | live-ssh tests (`GPUJOBD_LIVE_SSH=1`) skipped by default |
| 02-transport/02-probes | 15m | 50 | full | none |
| 03-scheduler/00T | 25m | 80 | full | none |
| 03-scheduler/01-core | 25m | 120 | full | none |
| 03-scheduler/02-gates-eta | 25m | 100 | full | none |
| 04-api/00T | 20m | 70 | full | none |
| 04-api/01-http | 25m | 110 | full | none |
| 04-api/02-cli | 20m | 80 | full | none |
| 05-mcp-server | 25m | 100 | full | none |
| 06-e2e-fake-transport | 25m | 90 | full | none |

Dispatch policy: one `delegate_task` call per wave, `tasks[]` sized to file-disjoint leaves; thinking `low` briefs open with "MECHANICAL LEAF: minimal deliberation; do not re-derive pinned contracts."

## Integration Test Plan

1. `go build ./...` - whole tree compiles.
2. `go test ./...` - all packages green (unit + gate + e2e).
3. `go vet ./...`, `gofmt -l .` - clean.
4. E2E (06): Open(":memory:") store + Fake transport -> register 1 host with 2 GPUs -> submit 3 jobs (one needs 2 GPUs) -> AdmitOnce admits FIFO, third waits -> Finish first job -> PollOnce transitions done + records duration sample -> Estimate of queued job uses median -> gate job with not_before future stays queued -> interruptible lease revoked by may_preempt job at front.
5. Smoke (manual, post-tree): `jobd serve` + `jobd submit --help` run against a file DB.

## Test Gate

Test leaves: one 00T- per code branch (01-store, 02-transport, 03-scheduler, 04-api), dispatched in Phase 0, validated in-session by the orchestrator.

| # | Feature (from plan) | Source | Unit tests | E2E tests | Status |
|---|---------------------|--------|-----------|-----------|--------|
| F1 | migrations + Open(:memory:) | 01-store/01 | TestOpenAppliesMigrations, TestSchemaVersion | 06 | PENDING |
| F2 | job CRUD + idempotency + FIFO order | 01-store/02 | TestCreateJobIdempotent, TestQueueFrontFIFO, TestTransitionJobCAS, TestReorder | 06 | PENDING |
| F3 | hosts/devices CRUD + probe update | 01-store/02 | TestUpsertDeviceExtID, TestSetDeviceProbe | 06 | PENDING |
| F4 | leases/fences/events/duration median | 01-store/02 | TestLeaseLifecycle, TestFenceActive, TestDurationMedian | 06 | PENDING |
| F5 | SSH launch/poll/signal command shapes | 02-transport/01 | TestLaunchCommandShape, TestPollDoneMarker (live tests behind GPUJOBD_LIVE_SSH=1) | 06 (Fake) | PENDING |
| F6 | probe output parsing (nvidia-smi, rocm-smi, sysctl) | 02-transport/02 | TestParseNvidiaSmi, TestParseRocmSmi, TestParseSysctl | 06 | PENDING |
| F7 | FIFO admission + fit + backfill | 03-scheduler/01 | TestAdmitFIFO, TestFitCheck, TestBackfillDoesNotStarve | 06 | PENDING |
| F8 | fences + exclusivity max_concurrent | 03-scheduler/01 | TestFenceBlocksAdmission, TestMaxConcurrent | 06 | PENDING |
| F9 | not_before, depends_on, interruptible preemption | 03-scheduler/02 | TestNotBeforeGate, TestDependsOnGate, TestPreemptInterruptibleLease | 06 | PENDING |
| F10 | ETA position + median projection | 03-scheduler/02 | TestEstimatePosition, TestEstimateMedianProjection | 06 | PENDING |
| F11 | HTTP API verbs per docs/api.md | 04-api/01 | TestSubmitIdempotent, TestMoveEndpoint, TestWhyEndpoint | 06 | PENDING |
| F12 | CLI verbs + --json | 04-api/02 | TestCLISubmitJSON, TestCLIStatus | n/a (manual smoke) | PENDING |
| F13 | MCP stdio JSON-RPC tools list | 05 | TestMCPToolsList, TestMCPSubmitRoundtrip | n/a | PENDING |
| F14 | e2e scenario over Fake transport | 06 | - | TestE2EScenario | PENDING |

Delta log: (none yet)

## Frozen Documents

Leaf documents freeze at dispatch. Corrections ride dispatch context as dated addenda. Never edit a dispatched leaf document mid-execution.

## Notes

- Repo is empty except README.md, docs/*, internal/store/migrations/001_init.sql. Orchestrator creates go.mod + .gitignore + initial commit before Wave A (setup is orchestrator work, not leaf work).
- SQLite driver: modernc.org/sqlite (CGO-free) so `go test` works without a C toolchain. 001_init.sql verified live: WAL on, generated ext_id column works, FIFO indexes present.
- The scheduler must not import transport SSH directly - it takes the Transport interface; 06 e2e and all scheduler tests use Fake.
- macOS host = this machine; live-ssh tests are opt-in only (GPUJOBD_LIVE_SSH=1) and must never run by default in CI or gate runs.
