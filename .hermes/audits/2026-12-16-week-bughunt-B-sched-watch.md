# Wave Scope B regression audit — scheduler + watchdog + watcher (read-only)

Repo: /Users/caimlas/git/gpu-jobd, branch main. Wave: `3dc541a..HEAD`.
Scope commits reviewed in depth: 22a2ded, 60aed98, 0dd1449, 19da4da, 532e0fb, daae2d8, d621b04, 2494dee, 5713afc.
Verification run: `go build ./...` clean; `go test ./internal/scheduler/ ./internal/transport/ ./internal/api/ ./internal/store/` all GREEN. (e2e/cli/mcp test run timed out mid-run — see DISCLOSURE.)

---

## Findings

### B1. HIGH — A failing occupancy tool with empty stdout parses as AUTHORITATIVE CLEAN (stderr discarded, exit status masked)

- **Where:** `internal/transport/ssh.go:307-309` (probe command), `internal/transport/ssh.go:389` + `internal/transport/probe.go:204-208` (rocm parse), `internal/transport/ssh.go:378` (cuda apps parse).
- **Evidence:** Every occupancy query ends in `2>/dev/null || true`:
  ```
  `echo ===ROCM_PIDS===; rocm-smi --showpids --json 2>/dev/null || true; `
  ```
  `SSH.run` returns only stdout (`sess.Stdout = &out`, ssh.go:157-160); stderr is captured solely for the error message and the exit status is masked by `|| true`. When `rocm-smi --showpids` fails (wedged driver, crash, timeout) it typically prints to **stderr** and leaves stdout **empty**. The section body is then empty, and `ParseRocmPIDsJSON` treats empty input as a live-tool idle verdict:
  ```go
  if len(doc) == 0 {
      return out, nil // silent (empty) output from a live tool: no processes
  }
  ```
  With `rocmProbed == true` (the separate `--showmeminfo` query happened to succeed), `attachForeign(&inv, pids, true, "rocm", false)` fires the trusted-empty fill (ssh.go:478: `len(byKey) == 0`) and stamps every rocm card with an explicit empty `ForeignPIDs` — which `RegisterHost` turns into `MarkDeviceForeign(occupied=false)` + `SetDeviceProbe` (scheduler.go:220-229), clearing stale occupied marks. Same shape on CUDA: a failing `--query-compute-apps` (empty stdout) with a successful main query yields "clean" for every cuda card via `busyClean=true`.
  The commit 60aed98 rule "empty valid output = authoritative clean" has no way to distinguish *idle output* from *failed output*, because the failure signal (stderr + exit code) is deliberately destroyed at the probe layer. This is exactly the #94 failure mode inverted: instead of a stale occupied mark never clearing, a false clean **clears real occupancy marks** and admission (`foreign_policy=fit`/`ignore`, or `block` after the mark is cleared) can place jobs onto occupied cards.
- **Fix shape:** Capture per-query success in the probe stream: wrap each occupancy query as `... ; echo ===RC:<n>===` (or emit `rc=$?` lines inside each section) and gate the trusted-empty fill on `rc == 0` in `assembleInventory`/`attachForeign`. Stop discarding stderr for the two occupancy queries (keep `|| true` but redirect stderr into the section, e.g. `2>&1`), so a crash banner parses as an error (= unknown) instead of vanishing.

### B2. MEDIUM — ROCm busy host: stale occupied marks and probe stamps on idle cards never refresh until the WHOLE host goes idle → permanent probe_stale loop

- **Where:** `internal/transport/ssh.go:443-484` (`attachForeign`, rocm `busyClean=false`), `internal/scheduler/scheduler.go:220-229` (SetDeviceProbe only when `foreign != nil`), `internal/scheduler/scheduler.go:408-411` (`probeFresh`).
- **Evidence:** 22a2ded gave CUDA per-card clean-on-busy-host (`busyClean=true`) but kept ROCm `busyClean=false`: "per-card 'no rows' is NOT a clean verdict on a busy host… only the fully-idle case fills." Consequence chain for a rocm host running one long-lived foreign process on card0 while card1's foreign job dies:
  1. card1 keeps `nil = unknown` occupancy (no clean fill on a busy host);
  2. `RegisterHost` skips `MarkDeviceForeign`/`SetDeviceProbe` for nil verdicts (scheduler.go:220: `if foreign != nil`), so card1's stored `foreign_occupied=1` mark survives (fleet.go:241-244 preserves it) and `last_probe_at` keeps aging;
  3. after `StaleProbeS` (300s) every job that could use card1 refuses `probe_stale` — forever, for as long as *any* process runs anywhere on the host (weeks under a resident inference server).
  The #94 goal was to stop stale marks blocking forever; on multi-card rocm hosts the fix only moves the stuck-forever condition from "mark never cleared" to "host never fully idle". Documented as deliberate fail-safe, but the operational trap (one resident process freezes all other rocm cards' truth indefinitely) is a regression-class change of rule: the old per-card-empty-clean rule (pre-60aed98) handled "card idle while sibling busy" and took it away without a replacement evidence path.
- **Fix shape:** Give rocm per-card usage evidence that does not depend on `--showpids` attribution: `--showmeminfo vram` already reports per-card used/free authoritatively — treat "card's used VRAM ≈ 0" as a per-card clean verdict (mirroring the CUDA busyClean logic), or stamp `last_probe_at` for unknown-verdict cards via a separate probe-stamp call so at least freshness recovers while occupancy stays conservative.

### B3. MEDIUM (arguably HIGH) — One failed launch aborts the entire PollOnce tick, fleet-wide: polls AND watchdog enforcement stall

- **Where:** `internal/scheduler/scheduler.go:937-951`.
- **Evidence:**
  ```go
  pid, err := s.tp.Launch(ctx, ref, cmd, j.LogPath)
  if err != nil {
      return fmt.Errorf("scheduler: launch job %d on %s: %w", j.ID, ref.Name, err)
  }
  ```
  The poll loop directly below was hardened for exactly this ("One dead host must not stall the fleet: log and advance the other jobs (audit fix #7)", scheduler.go:980-984 and 995-998), but the launch loop still early-returns. While one admitted job's target host is down (or SSH hangs/fails), every tick: (a) no other admitted job launches, (b) `ListJobs("running")` polling never runs, so (c) `runWatchdog` — which lives inside the poll loop — never executes: **deadline/stall enforcement is dead fleet-wide**, and done markers are never collected. ServeLoop only logs the error (service.go:755-756), so this persists silently for as long as the launch keeps failing. SSH dial timeouts (ConnectTimeout) multiply the stall per tick.
- **Fix shape:** Mirror audit fix #7 in the launch loop: `fmt.Fprintf(os.Stderr, ...)` + `continue` per job; optionally skip remaining launches for the same host but never `return` before the poll/watchdog phase.

### B4. MEDIUM — Broker refuses to start at all when any persisted host probe fails during `serve` boot

- **Where:** `cmd/jobd/main.go:114-118`.
- **Evidence:**
  ```go
  for _, h := range hosts {
      if err := sched.RegisterHost(h); err != nil {
          fmt.Fprintf(os.Stdout, "jobd serve: RegisterHost(%s): %v\n", h.Name, err)
          return 2
      }
  }
  ```
  The runtime loop tolerates a down host (probe tick logs and moves on, service.go:769-777), and audit fix #7 made per-job polling resilient, but startup still hard-exits if **one** persisted host is unreachable (reboot ordering: broker starts before a GPU host's sshd). A transient outage of one host takes the whole broker — and every queue it serves — offline.
- **Fix shape:** Log and continue at startup, matching the ServeLoop probe-tick behavior; the first probe tick will mark the host unreachable/stale anyway.

### B5. LOW — Lease idle-expiry evidence reads un-aged store data: dead-holder leases can live forever when probes stop, with no probe-age check

- **Where:** `internal/scheduler/watchdog.go:224-236` (`buildIdleEvidence`).
- **Evidence:** `busyDevice` is computed from `d.VRAMFreeMB`/`d.VRAMTotalMB` and `h.Load1` with **no freshness check** — unlike admission, which got `probeFresh` (issue #94). If a host becomes unreachable, its last successful probe's usage snapshot sits in the store indefinitely; a lease whose holder died just before the host went down keeps matching `ev.busyDevice[ext]` on that frozen snapshot and is re-stamped via `TouchLease` every tick (watchdog.go:283-289), defeating the entire "dead agents stop squatting GPUs" purpose of 532e0fb. The mirror-image case (fresh probe impossible → idle lease eventually expires correctly) is fine; this is the stale-busy direction that is unhandled.
- **Fix shape:** Apply the same `StaleProbeS` age check to evidence devices (`d.LastProbeAt`, `h.LastLoadAt`) — no fresh probe, no usage evidence.

### B6. LOW — Watchdog grace-KILL settles `timed_out` on the clock without observing death; a job that finished successfully at the deadline records `timed_out` and loses its exit code

- **Where:** `internal/scheduler/watchdog.go:133-141`, `internal/scheduler/scheduler.go:1000-1011`, `internal/transport/ssh.go:220-227` (done-marker precedence).
- **Evidence:** In the grace-expired branch, `settleWatchdog` transitions `running -> timed_out` immediately after sending KILL, without a Poll. If the job actually completed between the deadline breach and this tick (done marker says `exit=0`), the store records `timed_out`, no duration sample is taken, `depends_on` consumers see `timed_out` (still terminal, but semantically wrong), and the webhook reports the wrong terminal state. Related edge: if `settleWatchdog` errors in the grace path (`return true, false` after `takePending`), the next tick's exited path calls `takePending` again, gets `ok=false`, and emits `wdEvent` with `reason: ""` (scheduler.go:1005-1010) — an audit row with an empty watchdog reason.
- **Fix shape:** Before the clock settle, Poll once and honor a fresh done marker (exit code wins, mirroring Poll's own precedence rule); carry the pending reason through the error/retry path instead of re-reading an already-cleared map.

### B7. LOW — `admitWithFleet` swallows `admitJob` errors with zero visibility

- **Where:** `internal/scheduler/scheduler.go:819-822`.
- **Evidence:**
  ```go
  if err := s.admitJob(j, out, now); err != nil {
      return
  }
  ```
  A `TransitionJob` failure (store BUSY exhaustion, disk error) silently skips the job every tick: no stderr, no event, no refusal reason (`why` maps untouched), while the job sits queued. `logEvent` was deliberately made loud (audit fix #1) but this adjacent failure path was not.
- **Fix shape:** Log to stderr (and/or record a refusal-style event) before returning; the job retries next tick either way.

### B8. LOW — Refusal dedup is keyed on reason only; a materially changed situation with the same reason string is never audited

- **Where:** `internal/scheduler/gates.go:27-35`, `internal/scheduler/scheduler.go:804-810`.
- **Evidence:** `refuse` emits only when `s.lastRefusal[jobID] != reason`. The backfill-guard refusal reuses `"no_fit"` (scheduler.go:807): a job first refused `no_fit` for real capacity, then later refused by the backfill guard (different blocker, different detail) produces no new event, and the 14k-event fix makes the change invisible in the audit trail. Verified NOT broken for the brief-N questions: the **first** refusal is always emitted (fresh `lastRefusal` map), restart re-emits at most one event per job (documented), and `admitJob` clears the slate on re-queue (scheduler.go:883).
- **Fix shape:** Include a coarse detail discriminator (e.g. top offending ext_id/blocker id) in the dedup key, or emit an event when the detail's primary token changes while the reason stays.

### B9. LOW — `leaseActivitySweep` swallows ALL `ReleaseLease` errors, not just lost CAS races

- **Where:** `internal/scheduler/watchdog.go:301-303`.
- **Evidence:**
  ```go
  if err := s.st.ReleaseLease(l.ID, "expired", now); err != nil {
      continue
  }
  ```
  The comment says the CAS skip (concurrent release) is expected, but `ReleaseLease` also errors on genuine store failures (BUSY-after-retry, disk). Those silently skip expiry with no audit and no stderr — the sweep can no-op forever while appearing healthy.
- **Fix shape:** Distinguish "not held anymore" (RowsAffected==0 → skip quietly) from real errors (log to stderr like `logEvent` does).

### B10. INFO — `Options.IdleVRAMMarginMB` has no env knob although the docs pin the 256MB behavior; `placeable()` is dead code that has drifted from `fit()`

- **Where:** `cmd/jobd/main.go:104-108` (only `JOBD_LEASE_IDLE_S`/`JOBD_LEASE_IDLE_LOAD1` wired), `internal/scheduler/scheduler.go:467-490` (`placeable` — no callers outside tests; lacks the fenced→foreign→leased classification order `fit()` implements).
- **Fix shape:** Wire `JOBD_LEASE_IDLE_VRAM_MB`; delete or re-align `placeable` with `fit` to keep one admission predicate.

---

## Regression-class verification that came back CLEAN (for the record)

1. **Flow-around (0dd1449):** `staticUnsat` runs over `allHosts`/`allGpus` (registry-wide, host-state-independent) and fires only when NO device can *ever* match; a job satisfiable on another device never takes the unsat branch, and if the fleet later gains a matching label the job resumes normal admission (unsatisfiable_test.go:72-110 pins the starve case; the pinned-host/empty-pool cases deliberately stay `no_fit`). Unsat heads are checked BEFORE `preemptFrontLeases`, so an impossible head can no longer revoke leases either.
2. **First refusal emitted (0dd1449):** yes — `refuse` emits whenever the reason differs from the last recorded one, and the map starts empty; `admitJob` deletes the entry so a re-queued job re-audits.
3. **Tri-state occupancy consumers:** `fit()` handles fresh-foreign (foreign_work), stale-foreign (probe_stale), fit-policy stale (probe_stale), fit-policy fresh-short (foreign_fit), and unknown occupancy with no stored mark (placeable — conservative direction is preserved by host-level `up` gating, since a failed probe marks the host unreachable and drops it from `f.hosts`). `probeFresh` correctly requires `state=='ok'` after `MarkDevicesProbeStale`. The remaining gap is B2 (never-re-stamped rocm cards) — listed above.
4. **Lease holders (532e0fb):** human/MCP holders are protected by explicit `lease renew` (CLI/MCP/HTTP all wired: cli.go:1105-1117, mcp.go:686-694, server.go:586), broker jobs on leased devices count as evidence, and the 10-minute window is env-tunable/disable-able (`JOBD_LEASE_IDLE_S=0`). Gap is only the stale-evidence direction (B5).
5. **shell-quote (19da4da):** verified the compound quoting composes — `shellJoin` POSIX-quotes each argv element, then `Launch` escapes the resulting single string again for the `bash -c '...'` wrapper (`'\'''` dance); the incident shape `bash -lc '<multi-word>'` now round-trips. `runtime` matching: `''` matches all; unknown values are 400'd at submit (service.go:258-264); a valid-but-absent runtime stays dynamic `runtime_mismatch` (never a blocker) rather than static unsat — matches brief M.

---

## DISCLOSURE

- **Read:** full current source of `internal/scheduler/` (scheduler.go, unsatisfiable.go, watchdog.go, gates.go, cancel.go, orphan.go, shellquote.go), `internal/transport/probe.go`, `internal/transport/ssh.go` (probe/assemble/attach/Launch/Poll/Signal/run), `internal/store/leases.go`, `internal/store/fleet.go` (device/host methods), `internal/store/jobs.go` (CreateJob/Beat/ListJobs/QueueFront), `internal/api/service.go` (SubmitJob/RenewLease/RegisterHost/ServeLoop), `internal/api/submit_shape.go`, `cmd/jobd/main.go`, migrations 001/002/004/008; scope diffs of the 9 named commits (`git show`); targeted test files (unsatisfiable_test.go, watchdog_test.go, issue94_test.go headers, lease_activity_test.go header).
- **Did NOT read:** full bodies of most `*_test.go` files, `internal/mcp/`, `internal/cli/` (beyond lease/beat greps), `internal/web/` SPA, `internal/api/notify.go` beyond the loop, migrations 003/005/006/007 in full, `internal/transport/live_ssh_test.go` build-tagged paths, and any real rocm-smi/nvidia-smi host output beyond the fixtures quoted in comments/tests.
- **Did NOT run:** the live e2e/CLI/MCP suites (`go test ./internal/e2e/ ./internal/mcp/ ...` timed out at 400s twice and was abandoned — those packages' pass/fail status in this working tree is unverified; scheduler/transport/api/store are GREEN, build is clean). No live SSH probe was executed against a real GPU host, so B1/B2 rest on code-path analysis plus the fixtures in tests/comments, not a reproduced failure.
- **Not audited (out of scope):** store serialization/retry internals, web SPA auth, notify webhook delivery, MCP tool surface correctness.
