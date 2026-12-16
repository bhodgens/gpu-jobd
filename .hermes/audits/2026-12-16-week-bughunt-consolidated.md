# Weekly bughunt - consolidated report, 2026-12-16

Scope: last 7 days (2026-12-09..16) of commits, reviewed by 6 read-only
auditor subagents. REPORT ONLY - no fixes applied; fixes wait for owner
go-ahead.

## Wave anchors

- gpu-jobd: 3dc541a..HEAD (22a2ded), 64 non-merge commits, ~28k
  insertions. No prior audit existed; the full week is in scope.
- meept: 1a1680627..HEAD (fada95296), 12 non-merge commits (omni voice +
  TTS + docs). 1a1680627 is the prior campaign record (2026-12-11); the
  f7db594d0/f25a46ed6 fixes were already reviewed by that wave's
  disposition and are out of scope.
- Skipped, disclosed: antipythony (scripts + plan docs only this week),
  prismml-looped-llama.cpp (perf plan docs + a revert), meept-uptractor,
  inference-optimization, freefall, local-self-rsi (no app-code churn or
  docs-only).

## Baseline gates (run first, all green)

- gpu-jobd: go build ./... + go test ./... -count=1, 8/8 packages ok.
- meept: go build internal+cmd clean; go test ./internal/voice/...
  ./internal/voicechild/... ./internal/tts/... ./internal/voiceframe/...
  -count=1 all ok (voice 169s, voicechild 123s).

## Finding tally

| Severity | gpu-jobd | meept | Total |
|---|---|---|---|
| CRITICAL | 1 | 0 | 1 |
| HIGH | 11 (A:3, B:1, C:5, D:2) | 0 | 11 |
| MEDIUM | 12 | 3 | 15 |
| LOW/INFO | 14 | 11 | 25 |

All HIGH/CRITICAL findings below were parent-verified at file:line
against HEAD (22a2ded / fada95296) before entering this report.

## CRITICAL

- D1 (gpu-jobd, verified) - internal/api/server.go:22-24,63-72: the
  entire raw /v1/* API is unauthenticated ("Raw /v1/* stays
  unauthenticated for CLI/MCP clients" - grep confirms no auth check
  outside web.go). Anyone who can reach the port can submit jobs the
  scheduler SSH-launches on GPU hosts, register attacker SSH targets,
  release leases, and set device config. The web dashboard's cookie
  login gate protects only /web/api/*, which proxies the same mux also
  exposed at /v1/*. Fix shape: JOBD_API_TOKEN bearer gate on non-loopback
  peers, or loopback-only default bind.

## HIGH (all gpu-jobd; verified)

- A-1 - internal/store/jobs.go:25 + migration 007: idempotency_key is
  nullable but scanJob scans it into a plain string; legacy NULL rows
  after migration crash every job read with a Scan error. Auditor
  reproduced: brownfield v002 DB migrates clean, then ListJobs fails.
- A-2 - internal/api/service.go:419-423: containsNotFound loop bound
  i+8<=len(s) with s[i:i+9] panics on len==8 inputs; also skips matches
  for short strings. Latent: notFound() has no callers yet.
- A-3 - /v1/* unauth (same surface as D1, filed from the store/api side).
- A-4 - internal/api/service.go:293-296 vs scheduler.go:551-556: the new
  zero-requirements rejection 400s plain {"command":[...]} submits, but
  the scheduler's fit() has a legitimate need==0 CPU-only admission
  branch on non-cpu queues - the API now blocks a path the scheduler
  still handles.
- B1 - internal/transport/ssh.go:307-309,378,389 + probe.go:204-208:
  probe queries end in `2>/dev/null || true` and only stdout returns; a
  crashed rocm-smi with empty stdout parses as authoritative CLEAN and
  clears real foreign-occupancy marks. Idle vs failed output is
  indistinguishable at the parse layer.
- C1 - internal/scheduler/orphan.go:143 + ssh.go:266-276: KillGroup uses
  the caller's pgid verbatim (`kill -N -pgid`); Signal resolves the real
  pgid via ps but orphan cleanup does not. On the macOS nohup fallback
  (pgid != pid, the exact case d5e0278 created) group cleanup is a
  silent no-op - the leak 2cbd50d/23efe14 fixed reintroduced via the
  parallel kill implementation.
- C2 - ssh.go:230,271,290 + watchdog.go:135 + orphan.go:163: liveness is
  `kill -0 pid` with no start-time/cmdline ownership check; a reused pid
  wedges a job as running forever, and watchdog/orphan KILLs can hit an
  unrelated process that now owns the pid/pgid.
- C3 - ssh.go:130-163: the accepted ctx is never wired into sess.Run and
  the run holds the per-host session lock; one hung remote command
  stalls every Poll/Probe/Cancel/watchdog-KILL on that host forever.
- C4 - ssh.go:201-203,221,252: the job-326 quoting fix covered the
  command string only; donePath, log path, and ReadLog offset are
  interpolated into the remote shell line unquoted (partial-coverage
  class). Scheduler passes safe paths today; the seam is one bad path
  from remote execution.
- C5 - cmd/jobd/main.go:91 + cli.go:1273: both serve entrypoints
  hardwire transport.Config{}, so StrictHostKey/KnownHosts are
  unreachable from any binary; InsecureIgnoreHostKey (ssh.go:106-113)
  is the de-facto posture and the new headless identity fallback
  (50cb8ae) cements it. No supported path to secure host-key checking.
- D2 - web.go:60-62 + README.md:157: default admin/admin plus a
  README-recommended 0.0.0.0 binding; mitigation is a docs warning only,
  no startup guard (default bind 127.0.0.1:7677 is safe; README pushes
  off it).
- D3 - server.go:171 + service.go:291-294: lint_override is a plain
  bool on the unauthenticated POST /v1/jobs body - the CRITICAL vram
  lint is bypassable by any caller, and MCP documents the bypass to
  every LLM client (mcp.go:454).

## MEDIUM (highlights; full lists in the per-scope files)

gpu-jobd:
- A-5/A-6: error-status misclassification (all Service errors -> 400;
  host-register validation -> 502).
- A-8: notify retry budget consumed by transient errors; delivery
  permanently failed after 5 tries over 25s.
- A-9: raw s.db reads bypass the BUSY-retry wrappers the retry.go
  contract claims cover all writes (16 sites enumerated).
- A-10: migration 003 CHECK rebuild aborts boot if any legacy event row
  carries a type 003 dropped.
- A-11: explicit fit_margin_mb 0 silently becomes 2048.
- B2: ROCm idle cards on a busy host keep stale occupied marks and
  aging probe stamps until the whole host goes idle - the #94
  stuck-forever failure mode survives on multi-card rocm hosts.
- B3: one failed Launch aborts the whole PollOnce tick - no polls, no
  watchdog enforcement, fleet-wide (launch loop returns mid-loop; the
  poll loop was hardened but the launch loop was not).
- B4: broker hard-exits at startup when any persisted host probe fails.
- C6: SSH.Signal swallows delivery failures; Cancel against an
  unreachable host "succeeds" and the job holds its device forever.
- C7: SSH client lazy-dial race leaks connections and can Close a
  client another call is using.
- C8: SSH.Launch panics on a log path without '/' (slice on LastIndex).
- C9: probe_now accepted but never read; whole-row upsert clobbers
  existing host config.
- C10: done-marker write failure indistinguishable from job abort -
  a completed job can be recorded failed/orphaned with no exit code.
- D4: notify_url is an unauthenticated SSRF primitive (loopback/RFC1918/
  metadata IPs pass validation; payload echoes Signature/Submitter).
- D5/D6/D7: no login rate limit + 12h never-expiring session + cookie
  lacks Secure; CSRF invariant (JSON-only) unenforced; MCP job_wait
  blocks the whole stdio server (no leak - that class checked clean).

meept:
- A1/B4 (both scopes converged on it): qwen adapter silently drops
  omni_system_instruction - e736cc13e wires config -> ResolveOmni ->
  keys -> SessionConfig, gemini consumes it (gemini.go:316), qwen's
  sessionUpdatePayload (qwen.go:628-668) has no instructions field and
  zero test references. On a dashscope->qwen leg the employee's system
  instruction is discarded with no WARN; M20's "end-to-end wire" is
  missing its consumption half on one of two production vendors.
- A1: gemini emits every outputTranscription chunk as a FINAL said
  segment (gemini.go:715-719) - transcript fragments into N rows per
  answer; qwen parity is delta/final and diverges.
- A3: hosted tool-call correlation drops the call id at the frame
  boundary (keys.go:613-623); concurrent calls answer the wrong id
  (qwen pops pendingTools[0], gemini answers the last).
- meept B1 (LOW): the barge-in latch re-arm at stream install can
  consume an in-flight barge-in inside the interrupt/clear interleaving
  window (omni_leg.go:882-886); reasoned, not reproduced.

## Verified clean (positive controls)

- meept: close/emit race fixes cover all emit sites on both adapters;
  vendor mapping, hosted-tool declaration chain, and said-frame
  TUI/CLI/Dart parity checked clean; f25a resampler unchanged since
  (diff-verified); echoClock seam used by production code (dead-twin
  check PASS); b6ab43320 vacuity fixes spot-checked 3/3 real; slice
  safety on short audio buffers PASS; SPA textContent-only XSS posture
  holds (D11); MCP job_wait has no goroutine leak.
- gpu-jobd: refusal first-emit verified (empty dedup map); migration
  003-to-008 brownfield probe ran green in one process (A-1's NULL scan
  is post-migration read, not migration failure).

## Disclosure ledger

- Auditors ran static analysis + targeted package tests; nobody ran
  -race, a live broker, real SSH against a GPU host, or the e2e
  voice-omni suite. B1/B2 and C1-C5 are code-path analysis, not
  reproduced failures (motive incidents cited).
- gpu-jobd full suite re-run by auditor A covered store+api only;
  parent's full 8-package run stands as the baseline.
- Scope A's brownfield probe was one-process 001-to-008; no staged
  two-version upgrade with restart was tested.
- B-scope `go test` on e2e/mcp/cli timed out twice at 400s inside the
  auditor; those suites' status is unverified this wave.
- Leftover artifact: auditor A created cmd/brownfield-probe/ (a
  temporary main.go) inside gpu-jobd and disclosed it. Parent's removal
  attempt was blocked pending your consent - delete it with
  `rm -r ~/git/gpu-jobd/cmd/brownfield-probe` or say the word and it
  gets filed as a cleanup step of the first fix commit.
- Redaction pitfall handled: two apparent "mangled literal" findings
  were disproven via od -c / compiler before reporting (meept omni_leg.go
  APIKey display mask; qwenResponseCancel escaped-string artifact).

## Per-scope reports

- gpu-jobd/.hermes/audits/2026-12-16-week-bughunt-A-store-api.md
- gpu-jobd/.hermes/audits/2026-12-16-week-bughunt-B-sched-watch.md
- gpu-jobd/.hermes/audits/2026-12-16-week-bughunt-C-transport-cli.md
- gpu-jobd/.hermes/audits/2026-12-16-week-bughunt-D-web-mcp-api.md
- meept/.hermes/audits/2026-12-16-week-bughunt-A-omni-providers.md
- meept/.hermes/audits/2026-12-16-week-bughunt-B-voicechild.md
