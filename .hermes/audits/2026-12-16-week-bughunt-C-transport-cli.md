# Wave Scope C Regression Audit — transport + remote execution + CLI (READ-ONLY)

Repo: /Users/caimlas/git/gpu-jobd @ main, wave `3dc541a..HEAD` (63 commits total, **36 touch scope paths**: internal/transport/, internal/cli/, internal/e2e/, cmd/, plus the scheduler files transport feeds: scheduler.go/shellquote.go/orphan.go/cancel.go/watchdog.go).
Method: scope diff read, then current source read in full (ssh.go, sessionlock.go, fake.go, shellquote.go, orphan.go, cancel.go, watchdog.go, scheduler.go launch/poll/settle paths, cli.go plumbing + serve/hosts/beat, cmd/jobd/main.go, api/service.go host registration, e2e shellquote test).
Date: 2026-12-16. Auditor: scope-C subagent.

---

## Findings

### C1. HIGH — KillGroup assumes `pgid == pid`; on the macOS nohup fallback path orphan cleanup is a silent no-op exactly where the leak it was built for happens
- **Where:** internal/scheduler/orphan.go:143 (`pgid := *j.RemotePID // setsid wrapper: pid == pgid`) + internal/transport/ssh.go:266–276 (`KillGroup`) vs ssh.go:289–291 (`Signal`).
- **Evidence:** Commit d5e0278 added the nohup fallback (`command -v setsid >/dev/null && SETSID=setsid || SETSID=; $SETSID nohup …`), so on macOS the wrapper's **pgid != pid**. Commit 23efe14 fixed `Signal` to resolve the real group first (`P=$(ps -o pgid= -p %d …)`), but `KillGroup` was **not** given the same resolution — it takes the caller's pgid verbatim:
  ```go
  _, err := s.run(ctx, h, fmt.Sprintf("kill -%d -%d 2>/dev/null; true", num, pgid))
  ```
  and orphan.go hardcodes `pgid := *j.RemotePID` with the comment "setsid wrapper: pid == pgid". On a macOS target, `kill -TERM -<pid>` targets a group that does not exist, the error is swallowed by `2>/dev/null; true`, and the wrapper's children (llama-server, daemonized workers) survive — the exact orphan-VRAM leak 2cbd50d/23efe14 fixed for `Signal`, reintroduced through the parallel kill implementation. Partial-coverage class across parallel implementations.
- **Fix shape:** Resolve the real pgid inside `SSH.KillGroup` exactly like `Signal` does (`ps -o pgid= -p`), or have the scheduler stop assuming `pid == pgid` and let the transport own group resolution; add a live-SSH test with a pgid≠pid wrapper.

### C2. HIGH — pid-reuse-unsafe liveness and unowned-group kill: a reused pid/pgid can wedge a job running forever or get an unrelated process group KILLed
- **Where:** internal/transport/ssh.go:230 (`kill -0 %d`), ssh.go:271 (`kill -%d -%d`), ssh.go:290 (`kill -%d -- -$P`); escalation consumers internal/scheduler/watchdog.go:135 and orphan.go:163.
- **Evidence:** `Poll` step 2 is `kill -0 <pid> && echo running`. If the wrapper died without writing the marker (OOM-killed, `kill -9` from watchdog racing the marker write, host crash mid-job) and the pid is later reused, Poll reports `running` indefinitely. The deadline/stall watchdog then fires `Signal(..., "KILL")` / orphan cleanup fires `KillGroup(..., "KILL")` against the **stale** pid/pgid with zero ownership re-verification (no cmdline check, no start-time tracking). A reused pgid means `kill -KILL -- -<pgid>` terminates whatever unrelated process now owns that group on the GPU host. There is no evidence-of-ownership gate between "clock says escalate" and "signal fires".
- **Fix shape:** Before liveness-based decisions, record the wrapper's start time or cmdline at launch and verify `/proc/<pid>` (or `ps -o lstart=`) matches before signaling; treat a stale-pid signal as "gone" instead of "running".

### C3. HIGH — ctx is never wired into the SSH session: one hung remote command wedges the per-host lock and stalls Poll/Probe/Signal for every job on that host
- **Where:** internal/transport/ssh.go:130–163 (`run`), 134–136 (`sessionLock`), 159 (`sess.Run(cmd)`).
- **Evidence:** `run` accepts `ctx` but only consults it indirectly at dial time (`ssh.go:115-118`); `sess.Run` has no deadline, no goroutine watching `ctx.Done()`. The whole session lifetime holds the per-host mutex:
  ```go
  mu := sessionLock(h.SSHTarget); mu.Lock(); defer mu.Unlock()
  ...
  if err := sess.Run(cmd); err != nil {
  ```
  A stalled host (hung NFS `tail`, wedged `rocm-smi`, dead-but-TCP-alive link) blocks forever inside one `sess.Run`; every subsequent Poll (1 s cadence), Probe (60 s), watchdog TERM, Cancel and group cleanup on that host queue behind the same mutex and never run. The watchdog's clock keeps ticking but the kill it orders is queued behind the wedge — escalation is structurally undeliverable. Per-host (not global) locking is correct, and `defer mu.Unlock()` covers all error paths — the lock design is fine; the missing piece is session-level cancellation/timeout.
- **Fix shape:** Run `sess.Run` in a goroutine with a `select` on `ctx.Done()`/timeout, and use `ssh.Session.Signal`/`Close` on bail-out; optionally bound each `run` with a per-operation timeout derived from `PollIntervalS`/probe cadence.

### C4. HIGH — quoting fix stopped at the command string: every path interpolation into the remote shell line is unquoted (partial coverage, same incident class as job 326)
- **Where:** internal/transport/ssh.go:201–203 (Launch), 221 (Poll), 252 (ReadLog).
- **Evidence:** 19da4da quoted only the argv (`strings.ReplaceAll(cmd, "'", `'\\''`)` inside `bash -c '…'`), but the same printf lines interpolate paths bare:
  ```go
  "mkdir -p %q && … bash -c '%s; echo exit=$? > %s' >> %s 2>&1 & echo $!"
  // donePath, remotePath unquoted in the redirect positions
  fmt.Sprintf("cat %s 2>/dev/null || true", donePath)
  fmt.Sprintf("tail -c +%d %s 2>/dev/null || true", offset+1, remoteLogPath(logPath))
  ```
  `remoteLogPath` returns `$HOME/…` (intentionally unquoted so expansion happens), but the **remainder** of the path is not shell-safe-verified. Today the scheduler always passes `~/.gpu-jobd/logs/<id>.log` (safe); any future log path containing a space, `;`, `$`, or glob breaks silently or executes remote-side. `%q` on `logDir` emits **Go** escaping, not POSIX double-quote escaping (e.g. a path byte sequence like `\n` or `\t` round-trips differently), so even the one quoted site is not strictly correct.
- **Fix shape:** Single-quote the path tail (`'$HOME'` can't expand — use `"$HOME/…"` with the tail run through a double-quote escaper, or verify paths against the `shellSafeWord` charset at the API boundary and reject unsafe ones), and replace `%q` with an explicit POSIX escape helper.

### C5. HIGH — production wiring makes host-key verification unreachable: both serve entrypoints hardwire `transport.Config{}`, so `InsecureIgnoreHostKey` is the de-facto posture the identity fallback cements
- **Where:** internal/transport/ssh.go:106 (`ssh.InsecureIgnoreHostKey() //nolint:gosec`), 107–113 (StrictHostKey gate), cmd/jobd/main.go:91 and internal/cli/cli.go:1273 (both `transport.NewSSH(transport.Config{})`).
- **Evidence:** The `Config` surface supports `KnownHosts`/`StrictHostKey`, but nothing in the binary ever sets them — no flag, no env. NewSSH's own doc admits "TOFU is NOT performed". Commit 50cb8ae (identity-file fallback) exists precisely so a **headless, unattended** broker can connect with no agent — i.e. every real deployment now runs with unauthenticated host keys against GPU hosts that accept root-equivalent job execution. The fallback made insecure operation actually usable; there is no supported path to secure it.
- **Fix shape:** Add `--known-hosts` / `JOBD_KNOWN_HOSTS` (and `JOBD_STRICT_HOSTKEY=1` default-on for new deployments) plumbed into `transport.Config` in both serve paths; refuse to start with the identity-file fallback active *and* StrictHostKey disabled, or at minimum log a loud warning per dial.

### C6. MEDIUM — `SSH.Signal` swallows every delivery failure, so Cancel against an unreachable host "succeeds" and the job is stuck `running` (blocking its devices) forever
- **Where:** internal/transport/ssh.go:289–292 (the whole kill line ends `; true`; `run` returns nil), internal/scheduler/cancel.go:55–60, internal/scheduler/watchdog.go:111–114.
- **Evidence:** Cancel does `Signal(ctx, ref, pid, "TERM")`, gets nil (transport-level success only — dial still fails, but a healthy connection to a host where the signal did nothing also returns nil), marks the job `canceling`, and returns success. If the host is down at that moment, Poll errors each tick and the job stays `running`; `runWatchdog` short-circuits on `isCanceling` (`watchdog.go:112-114`), so even a deadline can never settle it. The job holds its device lease until a human intervenes.
- **Fix shape:** Distinguish transport-level failure from delivered-nothing success in `Signal` (drop the trailing `; true`, or verify via done-marker/kill -0 after a beat); on failed delivery let Cancel still mark `canceling` but exempt the job from the watchdog short-circuit so `gone` settles it to `canceled` when the host returns.

### C7. MEDIUM — `SSH.client` lazy-dial race leaks connections and can Close a client another in-flight call is using
- **Where:** internal/transport/ssh.go:68–87 (`client`), 144–146 (`drop` in `run`), 165–172 (`drop`).
- **Evidence:** The map lookup, the dial, and the map insert are three separate critical sections: two goroutines missing the cache both dial; the second `s.hosts[h.SSHTarget] = &sshClient{…}` **overwrites** the first entry without `Close()`ing it — a leaked authenticated SSH connection per race. Separately, `run`'s stale-connection retry calls `s.drop(target)`, which Closes a client a sibling goroutine may be mid-`NewSession` on (its failure is then misattributed as a second stale dial rather than a closed connection). Not covered by the per-host session lock, which is acquired only inside `run` around the whole op — the race is in the cache layer above it.
- **Fix shape:** Singleflight the dial per SSHTarget (per-host dial mutex), and on insert Close-and-drop any pre-existing entry; make `drop` compare the client pointer it removes.

### C8. MEDIUM — `SSH.Launch` panics on a log path without `/` (slice-bounds on `LastIndex` result)
- **Where:** internal/transport/ssh.go:200.
- **Evidence:**
  ```go
  logDir := remotePath[:strings.LastIndex(remotePath, "/")]
  ```
  `remoteLogPath` passes through any path that is neither `~/…` nor under the broker home unchanged; a bare relative path (`"job.log"`) yields `LastIndex == -1` and `remotePath[:-1]` panics the broker goroutine (PollOnce → ServeLoop). Latent today (scheduler always sends `~/…`) but the transport is a public seam and `remoteLogPath`'s pass-through branch explicitly permits other shapes.
- **Fix shape:** Guard `idx < 0` → use `"."` as logDir (or reject non-absolute/tilde log paths in `Launch` with a clear error).

### C9. MEDIUM — `POST /v1/hosts`: `probe_now` is accepted but never read; registration always probes synchronously on the request goroutine, and upsert resets an existing host's fields
- **Where:** internal/api/service.go:493 (`ProbeNow *bool // default true` — only occurrence in non-test code), 498–518 (`RegisterHost`), internal/scheduler/scheduler.go (`RegisterHost` probes with `context.Background()`).
- **Evidence:** The request struct documents `probe_now` default true, but `req.ProbeNow` is never consulted — `{"probe_now": false}` still runs the synchronous probe, which on an unreachable host blocks the HTTP handler for the full connect timeout (10 s default) and marks devices probe-stale. Re-adding an existing host rebuilds `store.Host{State:"unreachable", ProbeIntervalS:60, Tags:req.Tags…}` and upserts it, silently clobbering previously configured fields on that row (probe interval, tags) with request defaults.
- **Fix shape:** Honor `ProbeNow` (skip the probe, let the serve loop probe), and diff-patch existing hosts instead of whole-row upsert, or document `hosts add` as create-only with a distinct update verb.

### C10. MEDIUM — done-marker write failure is indistinguishable from "job aborted": a completed job can be misreported `failed/orphaned` with no exit code
- **Where:** internal/transport/ssh.go:201–203 (marker written inside the detached wrapper: `echo exit=$? > <done>`), 218–238 (`Poll`), internal/scheduler/scheduler.go:1056–1075 (gone → `failed`).
- **Evidence:** The marker write happens after the command, inside the wrapper. If the wrapper itself dies before the write (watchdog/cancel KILL or TERM landing on the group between child exit and `echo`, OOM kill, full disk — the write failure is silent under nohup), Poll finds no marker and falls to `kill -0`, which reports `gone`, and PollOnce settles the job `failed` with reason `orphaned` even though the command itself may have exited 0 with a full log. Nothing distinguishes "marker lost" from "job aborted", and the exit code is unrecoverable. Conversely, a **partial/corrupt** marker (`exit=` followed by garbage) is tolerated by `parseDoneMarker` returning false — then the same gone-misreport applies.
- **Fix shape:** On the `gone` path, ReadLog for an `exit=`-bearing tail or record `marker_missing` in the failure detail; write the marker via `trap`/before-echo fallback (`echo exit=$? > done || echo exit=255 > done`) and consider writing it under a unique temp name + atomic mv.

### C11. LOW — job log + done-marker files are never cleaned up on targets (unbounded debris, one pair per job forever)
- **Where:** internal/transport/ssh.go:199 (`donePath := remotePath + ".done"`); no removal exists anywhere in the transport (grep: no `rm ` in ssh.go).
- **Evidence:** Launch creates `<log>` and `<log>.done` on the target; Poll consumes the marker but neither the scheduler nor the transport ever removes it (or the log) after the job settles. On long-lived GPU hosts under job churn this is unbounded file growth in `~/.gpu-jobd/logs/`. Mapping itself is consistent (Launch/Poll/ReadLog all go through `remoteLogPath`), so no cross-home debris — just growth.
- **Fix shape:** Add a retention sweep (`find ~/.gpu-jobd/logs -name '*.done' -mtime +N -delete` + matching logs) or delete the marker in `startGroupCleanup`'s tail.

### C12. LOW — two near-identical `serve` implementations already coexist; one is dead code and both are drift-prone
- **Where:** cmd/jobd/main.go:36–38 (`case "serve": return serveRun(...)`) intercepts before cli.Main, making internal/cli/cli.go:1246 (`cmdServe`) unreachable from the binary; both wire the identical store→transport→scheduler→api stack (~90 duplicated lines).
- **Evidence:** They have already drifted cosmetically (exit-code helpers vs literals; `testingUnderGoTest` vs `underGoTest`). Any future transport/wiring fix (e.g. C5's KnownHosts plumbing) must land twice or only one path gets it — the exact partial-coverage class this wave repeatedly hit.
- **Fix shape:** Delete `cli.cmdServe` or make `cmd/jobd` call it; keep one wiring function.

### C13. LOW — serve handles only `os.Interrupt`; SIGTERM (systemd/docker stop) kills the broker hard with no graceful shutdown
- **Where:** cmd/jobd/main.go:121, internal/cli/cli.go:1303 — `signal.NotifyContext(context.Background(), os.Interrupt)`.
- **Evidence:** Under a unit-file or container stop, SIGTERM hits default disposition: `srv.Close()` never runs, ServeLoop never unwinds, in-flight PollOnce is severed mid-tick. Detached jobs survive by design, but pending watchdog/orphan escalation maps (in-memory, documented restart trade-off) are lost **plus** the 90 s systemd kill-delay is burned for nothing.
- **Fix shape:** `signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)` in both serve paths.

### C14. LOW — CLI: a literal `--` positional is impossible, and `beat`/`cancel` interpolate the id into the URL path unescaped
- **Where:** internal/cli/cli.go:181–217 (`parseArgs` splits on the **first** `--` unconditionally), 819 (`call("POST", "/v1/jobs/"+rest[0]+"/beat", …)`), same shape in cancel/move.
- **Evidence:** `parseArgs` pre-scans and splits at the first `--`, so a command that genuinely needs a `--` argument (e.g. `bash -lc 'x -- foo'` passed element-wise) cannot be expressed; and a positional containing `/` or `?` (user error) silently hits a different route rather than a 4xx. Minor, but the terminator fix (380b8f2) introduced the first behavior.
- **Fix shape:** Use stdlib `fs.Parse`'s own terminator semantics after stripping only the intended first `--` (documented as belonging to submit), or only split `--` in verbs that take a trailing command; `url.PathEscape` job ids.

---

## Verified-clean checks (no finding)

- **Per-host vs global session lock:** `sessionMus sync.Map` keyed by `SSHTarget` (sessionlock.go:13–18) — per-host, unrelated hosts never serialize; `defer mu.Unlock()` releases on every path. Correct as designed (the *hang* risk is C3, not the lock scope).
- **`SSH.Close` idempotency:** second call iterates the reset map, returns nil. Clean.
- **Done-marker checked before liveness** (Poll order, ssh.go:218–237) matches docs/transport.md and correctly beats pid reuse **when the marker exists**.
- **Identity fallback ordering:** agent preferred when it lists keys; fallback parses only passphraseless `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}`; encrypted keys skipped, never prompted; fallback changes auth only — host-key callback untouched by 50cb8ae (the weakening is C5's pre-existing config wiring, not the fallback).
- **Signal TERM→KILL escalation order** (watchdog/orphan TERM first, KILL after `GraceTermS`) is correct; both escalations never double-fire (pending maps take-and-delete under mutex).
- **`shellJoin` quoting** (shellquote.go) is POSIX-correct including the `'\\''` dance; pinned by e2e tests including the inner-quote case.
- **Redaction pitfall:** all quoted code above was read from on-disk source with a compiler-clean `go vet`-able tree; no masked literal was treated as evidence.

## DISCLOSURE

- Read-only audit: no repository file was edited; the only write is this report file.
- Analysis is static (source + git diff review). No live SSH host, no long-running job, and no real rocm-smi/nvidia-smi output was exercised; live-path findings (C1, C2, C3, C4) are code-reasoned from the diff and source, each anchored to the incident commits that motivate them, not reproduced at runtime.
- Go build/tests were not executed in this audit (baseline gates were stated GREEN by the orchestrator); findings C8 and C14 are reachable-by-code-path claims, not failing-test reproductions.
- Scope was transport + remote execution + CLI + e2e wiring; scheduler admission/probe-parser internals were read only where transport feeds them (launch/poll/signal/settle/escalate). Occupancy parser shape (60aed98) was checked only at its `KillGroup`/poll-adjacent touchpoints and is otherwise out of scope.
- Commit count: 36 of the 63 wave commits touch the declared scope paths; all 36 titles were reviewed, diffs of the 14 key commits were read in full.
