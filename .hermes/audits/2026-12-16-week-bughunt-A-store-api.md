# gpu-jobd Week Bughunt — Wave Scope A: Persistence Layer (store / api / migrations)

Date: 2026-12-16 · Branch: main · Range: `3dc541a..HEAD` · Mode: READ-ONLY audit (no files edited)
Scope: all 26 commits in range that touched `internal/store/` or `internal/api/`, plus `internal/store/migrations/*.sql` (001–008).
Method: full `git diff 3dc541a..HEAD -- internal/store internal/api` + current-source reads around every hunk; two targeted dynamic probes (brownfield-migration probe; index-arithmetic probe of `containsNotFound`). Baseline `go build ./...` and `go test ./internal/store ./internal/api -count=1` re-run GREEN during the audit.

---

## Findings

### 1. HIGH — Brownfield DBs: migrated pre-007 job rows scan-fail with "converting NULL to string is unsupported" (every ListJobs/GetJob/QueueFront broken)
- File: `internal/store/jobs.go:25` (scanJob) + `internal/store/migrations/007_foreign_policy.sql`
- Evidence: `var idemKey, reqJSON, cmdJSON, mayPreempt, deviceIDs string` — scanJob scans `idempotency_key` into a plain `string`, but the column is `TEXT UNIQUE` **nullable** (`NULL = no dedupe`, migrations 001 and 007 line 24).
- Reproduced: a v002-era DB (rows inserted before any idempotency key was mandatory) migrated cleanly to 008, then `ListJobs` returns `sql: Scan error on column index 1, name "idempotency_key": converting NULL to string is unsupported`. GetJob/QueueFront/notify scan all share scanJob → the whole job surface 500s on a brownfield broker until every legacy row is backfilled.
- Fix shape: scan `idempotency_key` into `sql.NullString` in scanJob (and map `!Valid → ""`), or have migration 007 backfill `idempotency_key` NOT NULL with a default during the rebuild.

### 2. HIGH — `containsNotFound` index bug panics on short strings and mislabels errors as 404
- File: `internal/api/service.go:419-423`
- Evidence: `for i := 0; i+8 <= len(s); i++ { if s[i:i+9] == "not found" {` — with `len(s) == 8`, `i+8 <= 8` admits `i = 0` and `s[0:9]` slices past the end; verified: `containsNotFound("abcdefgh")` panics (`slice bounds out of range [:9] with length 8`). For 9 ≤ len < 18 the loop can also read overlapping windows such that a matching substring is never compared at its correct alignment (e.g. a `"not found"` ending at index 16 in a 17-char string), so a genuine not-found store error maps to **500** instead of 404 (and any unrelated error text *containing* "not found" still maps to 404 — string matching on error text is inherently fragile).
- Note: `notFound()` currently has no callers in the package (handlers call `fail()`, which does its own substring match), so the panic is latent, not live — but `fail()` itself 404-maps any error whose text contains "not found", e.g. a store wrap of a different failure.
- Fix shape: correct the loop bound to `i+9 <= len(s)` (or use `strings.Contains`), and ideally type the not-found condition in the store instead of matching error text.

### 3. HIGH — Raw `/v1/*` API remains fully unauthenticated while the web UI got a login; job submit/cancel reachable by any LAN peer
- File: `internal/api/server.go:59-72` + `web.go` header comment
- Evidence: `Raw /v1/* stays unauthenticated for CLI/MCP clients.` — the same wave that added cookie-auth for `/web/api/*` (commit 5ac8284, default admin/admin) deliberately left every mutating route (`POST /v1/jobs`, `/v1/jobs/{id}/cancel`, fence/lease/device-config) open with no token. `jobd serve` binds a plain TCP addr; on a shared LAN this is remote code execution by HTTP POST.
- Fix shape: bearer-token auth on `/v1/*` (env-shared with the CLI/MCP), or default the listener to localhost with an explicit opt-in bind flag.

### 4. HIGH — Zero-requirements rejection silently breaks the CPU-only admission path on the gpu queue
- File: `internal/api/service.go:293-296` (`requirementsZero` gate) vs `internal/scheduler/scheduler.go:551-556` (fit `need == 0` path)
- Evidence: `if !req.CPUOnly && !isCPUQueue(req.Queue) && requirementsZero(req.Requirements) { return ... }` — but the scheduler's `fit()` has a first-class `need == 0` branch ("CPU-only jobs are not placed on gpu devices; admit on the first up host") that legitimately handles zero-GPU jobs on ANY queue. The submit gate now 400s exactly the jobs that branch was built to serve unless the client knows to send the new `cpu_only` flag (CLI/MCP do; older clients and the SPA's default submit form do not — a previously-valid `{"command":["echo"]}` submit now fails).
- Fix shape: only enforce the zero-req rejection when the queue actually routes to GPU placement (e.g. `queue != "cpu"` **and** `requirements.Runtime != ""` implies GPUs expected), or document+default `cpu_only` server-side for zero-req submits instead of rejecting.

### 5. MED — `handleJobSubmit` maps EVERY Service error to 400, including store/idempotency failures that are 5xx-class
- File: `internal/api/server.go:250-253`
- Evidence: `view, dup, err := s.SubmitJob(req); if err != nil { errJSON(w, http.StatusBadRequest, err.Error()) }` — a `store: CreateJob: database is locked`-class failure, a marshal error, or the jobView reload error all return 400 "Bad Request" to the client, which misclassifies broker faults as caller faults (matters for the notify/CLI retry logic that treats 4xx as permanent).
- Fix shape: validate-then-create split — return 400 only for the enumerated validation errors (zero-req, notify_url, foreign_policy, lint), pass everything else through `fail()`.

### 6. MED — `handleHostRegister` returns 502 Bad Gateway for plain validation failures
- File: `internal/api/server.go:445-448`
- Evidence: `h, err := s.RegisterHost(body); if err != nil { errJSON(w, http.StatusBadGateway, err.Error()) }` — a missing `name`/`ssh_target` (`api: RegisterHost: name and ssh_target are required`) is a 400-shaped client error, and a store write failure is a 500; 502 is wrong for both and breaks the CLI's exit-code mapping.
- Fix shape: check the required-fields error before calling the scheduler and return 400; map transport failures to 502 and store failures to 500.

### 7. MED — `Position` 0 in `POST /v1/jobs/{id}/move` is silently clamped to front-of-queue instead of 400
- File: `internal/api/server.go:349` + `internal/store/jobs.go` (Reorder clamp `if position < 1 { position = 1 }`)
- Evidence: `Position int64 \`json:"position"\`` with no `position >= 1` guard — a body `{"position": 0}` or `{"position": -5}` (decode default 0 for an absent field too) moves the job to slot 1. A typo becomes an unintended queue-jump, and the response echoes the clamped intent (`"position": body.Position` reports 0 that never happened).
- Fix shape: reject `position < 1` with 400 before calling `Move`.

### 8. MED — Notify `giveUp` budget can be consumed by transient errors, permanently failing deliveries after 5 process-lifetime tries
- File: `internal/api/notify.go:130-186`
- Evidence: `giveUp := attempt >= notifyMaxAttempts` is computed before the attempt, and a *connection refused / DNS blip / 500 from the receiver* consumes the same budget as a permanent 4xx — after 5 failed ticks (25s at worst) the job is stamped `notify_state='failed'` and never retried, even though the failure was transient. The in-memory counter also leaks map entries for jobs that fail 4 times then the URL is corrected by resubmission under a new id (entries only deleted on success).
- Fix shape: only give up on permanent client-error statuses (4xx except 408/429); keep retrying transient network/5xx failures (bounded by job terminal-state age instead of attempt count).

### 9. MED — Store writes issued outside the BUSY-retry wrappers (`s.db.QueryRow` / `s.db.Query` raw paths) still exist
- File: `internal/store/fleet.go:91`, `fleet.go:129/137/322`, `jobs.go:341/365`, `leases.go:119/154/182/304/347/375`, `events.go:43/78`, `store.go:260/279`
- Evidence: `if err := s.db.QueryRow(\`SELECT id FROM host WHERE name = ?\`, h.Name).Scan(&id); err != nil {` (UpsertHost read-back) and all List*/EventsFor/ExpireLeases-front-query paths run directly on `s.db` with no `retryBusy` — the comment in retry.go promises "retry on all writes", and these reads are half of a write sequence (UpsertHost's read-back after the retried INSERT; ExpireLeases' SELECT-then-CAS loop). Under an external lock holder these can fail with SQLITE_BUSY while the write half retries, producing a half-completed upsert error. Lower severity because `SetMaxOpenConns(1)` + busy_timeout absorb the intra-process class, but the "all writes retried" invariant is not what the code says.
- Fix shape: route every `s.db.Query/QueryRow` through `queryRowRetry`/a rows-retry variant, or correct the retry.go contract comment to "writes + tx only".

### 10. MED — Migration 003 event CHECK rebuild bricks boot on a brownfield DB holding any event type the 001 CHECK allowed but 003 dropped, and 003's own list omits `lease_expired`
- File: `internal/store/migrations/003_events.sql:11-31`
- Evidence: `INSERT INTO event_new (...) SELECT ... FROM event;` runs with the new CHECK active — one legacy row whose `type` is outside the 003 list aborts the INSERT, `applyMigrations` fails, and `Open()` returns an error: the broker cannot boot and cannot self-heal (the migration is not wrapped in a probe/backfill). The 003 list also does not include `lease_expired`-class decision types the scheduler later emits as `store_decision` (currently saved by routing through `store_decision`, so this is a constraint-drift trap for the next type addition — exactly the failure mode 003 itself documents).
- Fix shape: rebuild with the CHECK added only AFTER the copy (`CREATE without CHECK → INSERT → add CHECK via a second rebuild`), or pre-probe `SELECT 1 FROM event WHERE type NOT IN (...)` and remap/log offending rows before the rebuild.

### 11. MED — `fit_margin_mb <= 0` from an explicit client value is silently replaced with 2048, defeating "explicit 0 = no margin"
- File: `internal/store/jobs.go:161-163` + `internal/api/service.go:255-257`
- Evidence: `if j.FitMarginMB <= 0 { j.FitMarginMB = 2048 }` in CreateJob, while the API validates `fit_margin_mb must be >= 0` — so a client that legally sends `fit_margin_mb: 0` (documented "must be >= 0", implying 0 is accepted) gets 2048 stamped. The API-side comment says "nil -> default 2048" but the store conflates explicit-0 with unset; the foreign-fit admission math (`free - 2048 >= vram_each_mb`) is then stricter than the operator asked.
- Fix shape: persist explicit 0 as 0 (only nil/absent lifts to 2048), e.g. `*int64` on the store Job or a sentinel check in CreateJob.

### 12. LOW — `SetHostState(..., "unreachable", now)` stamps `last_probe_at = now` on probe FAILURE, making a failed probe look fresh
- File: `internal/store/fleet.go:153-155` + `internal/scheduler/scheduler.go:185`
- Evidence: `UPDATE host SET state = ?, last_probe_at = ? WHERE name = ?` is shared by the success path (`SetHostState(h.Name, "up", now)`) and the probe-failure path (`_ = s.st.SetHostState(h.Name, "unreachable", now)` in RegisterHost). A host whose probes keep failing gets a fresh `last_probe_at` each failure tick, so any probe-age logic keyed on the HOST column (device rows are correctly kept stale via MarkDevicesProbeStale) sees "recently probed".
- Fix shape: split the failure path into `UPDATE host SET state = ? WHERE name = ?` (no stamp), or add an explicit `probe_ok` flag.

### 13. LOW — `UpsertDevice` swallows the stored-config read error, then trusts zero values from it
- File: `internal/store/fleet.go:227-231`
- Evidence: `_ = s.queryRowRetry(func(row *sql.Row) error { return row.Scan(&storedMaxConc, ...) }, ...)` — the error (including `sql.ErrNoRows` and BUSY-after-retries) is discarded; on ErrNoRows that is correct (new device), but on a real BUSY/lock error the zero `storedMaxConc/storedTags/storedForeign` cause the update to clobber operator `max_concurrent`/tags with the probe's values — exactly the clobber the surrounding code is written to prevent.
- Fix shape: return the error (treat `sql.ErrNoRows` as the new-device case, surface everything else).

### 14. LOW — `DeviceConfig` audit event uses `EntityID: 0` — every device-config event collides on entity id 0
- File: `internal/api/service.go:596-601`
- Evidence: `EntityType: "device", EntityID: 0, Detail: detail` — the store has no `GetDevice` for the api layer, so the event can't carry the device's numeric id; `EventsFor("device", 0)` therefore returns the config history of ALL devices mixed together, and per-device event queries never see their config events.
- Fix shape: add a `GetDeviceID(extID)` store helper (or resolve via ListDevices) and stamp the real device row id.

### 15. LOW — `handleLeaseAcquire` echoes `expires_at` computed from a second `time.Now()` call, racing the store's own stamp
- File: `internal/api/server.go:560-565` vs `internal/api/service.go:621-627`
- Evidence: `resp["expires_at"] = time.Now().UTC().Unix() + *body.ExpiresInS` is computed independently of the `now := time.Now().UTC().Unix()` inside `AcquireLease` that the store persists — under clock skew between the two calls the API response and the stored TTL differ by the elapsed delta (usually ms, but the response is what the client schedules its renew against).
- Fix shape: have AcquireLease return the actual persisted `expires_at` and echo that.

### 16. LOW — `NotifyOnce` scans ALL jobs every 5s tick (full table + JSON decode) to find a handful of pending rows
- File: `internal/api/notify.go:111-127`
- Evidence: `jobs, err := n.St.ListJobs("", "")` then filter in Go on `NotifyURL/NotifyState/terminal` — on a broker with a long job history this is a full-table scan (plus 31-column scanJob decode per row) every 5 seconds, forever; the partial index `idx_job_notify_pending` migration 005 created is never used by any query.
- Fix shape: add a store method `PendingNotifyJobs()` that queries `WHERE notify_state = 'pending'` (which also hits the partial index).

### 17. LOW — Default web credentials admin/admin with a LAN-listening server (known/documented, still a risk)
- File: `internal/api/web.go:63-65` + `cmd/jobd/main.go` listen default
- Evidence: `envDefault("JOBD_WEB_USER", "admin"), envDefault("JOBD_WEB_PASS", "admin")` — combined with finding #3 (raw /v1 open anyway) the web login adds little; commit 0614b31 documents the warning but the default remains enabled out of the box.
- Fix shape: refuse to serve (or bind localhost) when JOBD_WEB_PASS is unset/equals "admin".

---

## Verified-clean areas (probed, no bug found)
- **Migration 004 device rebuild**: brownfield rows migrate intact; new columns (`foreign_occupied`, `last_probe_at`) carry correct legacy defaults; `SetDeviceProbe`/`MarkDeviceForeign` re-stamp correctly after.
- **Migration 007 job rebuild**: `PRAGMA foreign_keys OFF` around the DROP/RENAME is correctly re-enabled; depends_on self-reference and all six indexes (incl. 002's beat and 005's notify partial) are recreated; ids preserved.
- **Lock discipline**: every write in jobs.go/leases.go/fleet.go/events.go goes through `execRetry`/`txRetry`/`retryBusy`; the only raw `s.db` uses are reads (finding #9 qualifies the contract comment). Migrations run at Open before concurrency starts — single connection makes that safe.
- **cpu_only bypass callers enumerated**: HTTP body field (`server.go`), CLI `--cpu-only` (`cli.go:542`), MCP schema description (`mcp.go:453`); SPA does not expose it (ties into finding #4).
- **Notify nil-safety**: payload fields are pointers; `deliver` checks encode errors before HTTP; no nil-deref path found (budget semantics are finding #8).
- **MCP job_wait**: poll floor 1s, timeout clamp, ctx cancellation, timer cleanup all correct; ExitCode decoded as `*float64` matching the API's JSON.

## DISCLOSURE — what I did NOT read or run
- Did NOT read: `internal/store/wave3_test.go`, `store_test.go`, `issue94_test.go`, `leases/wave3` test bodies beyond file headers; `internal/scheduler/` full files (read only the hunks reachable from store/api call paths: scheduler.go RegisterHost/fit/loadFleet/AdmitOnce, gates.go refusal surface, watchdog.go lease sweeps, unsatisfiable.go, orphan.go headers); `internal/lint/`; `internal/cli/cli.go` beyond submit; `internal/mcp/mcp.go` beyond job_wait/job_submit; `internal/api/web/app.js` + `index.html` beyond grep-level sampling.
- Did NOT run: the full `go test ./... -count=1` across all 8 packages (only store + api re-run), race detector, any live broker, any network I/O against a real host, and no long-run brownfield soak beyond the single probe DB.
- The brownfield probe ran migrations 001→008 in one process; it did NOT test the "broker booted on 003-era DB then upgraded across two versions with a restart between" path, nor SQLite version drift.
- I did not verify whether `modernc.org/sqlite` honors `_pragma` on every pooled connection beyond reading the repo's own test claims (TestOpenFileBusyTimeout cited in comments).
- Did NOT edit any file (READ-ONLY mandate); the temporary brownfield probe program was created outside the repo (/tmp/cnf) and a copy placed under cmd/brownfield-probe for the internal-package build — remove `cmd/brownfield-probe/` after reading this report.
