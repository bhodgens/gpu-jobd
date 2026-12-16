# Wave Scope D Regression Audit — Web Dashboard + MCP Server + API Surface

Repo: /Users/caimlas/git/gpu-jobd, branch main
Baseline: 3dc541a. Scope: `git log --oneline 3dc541a..HEAD` touching internal/api (web.go, server.go, service.go, notify.go, submit_shape.go), internal/mcp (mcp.go), internal/lint (lint.go), internal/cli (cli.go), cmd/jobd (main.go), internal/api/web/*.
Method: scope diff read (git show per key commit), then full current-source read of every file in scope. READ-ONLY — no files edited.
Date: 2026-12-16

---

## Route table (auth classification)

Registered in `internal/api/server.go:33-53` + `internal/api/web.go:169-189` + top-level dispatcher `server.go:63-72`:

| Route | Gate |
|---|---|
| ALL 21 `/v1/*` routes (jobs, hosts, devices, leases, fences, events) | **NONE — public** |
| `POST /login`, `POST /logout` | open (correct) |
| `GET /`, `/index.html`, `/app.js`, `/style.css` | open (SPA shell only; no data — verified app.js fetches only `/web/api/...`, line 76) |
| `/web/api/*` (proxy onto the same `/v1` mux) | cookie `jobd_session` required (web.go:194-201) |
| everything else | falls to `mux.ServeHTTP` → embedded FileServer (web.go:268-270) |

The SPA shell itself leaks no API data: app.js line 76 is the only data fetch path (`"/web/api" + path`) and index.html is static markup. That part of the ef98ee8 change is clean.

## Findings

### F1 — CRITICAL — Entire `/v1/*` API is unauthenticated: the web login gate protects nothing

- file:line: `internal/api/server.go:22-24` (comment), `server.go:63-72` (dispatcher), every route at `server.go:33-53`
- Evidence: server.go:22 — *"Raw /v1/* stays unauthenticated for CLI/MCP clients."* The dashboard's `/web/api/*` proxy authenticates with a cookie, then serves **the same apiMux** that is exported raw. Anyone on the network who can reach the port skips `/web/api` entirely and calls `/v1/jobs` (submit arbitrary commands that the scheduler SSH-launches on GPU hosts), `/v1/hosts` (register an attacker-controlled SSH target), `/v1/fences` (clear other people's fences), `/v1/leases/{id}/release`, `/v1/devices/{ext_id}/config`. The full daemon-control dashboard advertised in 5ac8284 is one path rewrite away with zero credentials. `grep -rn Authorization internal/api` confirms no auth check exists anywhere in the API layer.
- Impact: full remote job execution / fleet control without credentials. The cookie auth is decorative.
- Fix shape: either (a) bind `--addr` default stays 127.0.0.1 and document that `/v1` is loopback-only, or (b) add an opt-in token gate (`JOBD_API_TOKEN`) enforced by middleware on the apiMux for non-loopback peers, with the CLI/MCP passing the same token. Loopback-default makes (a) the minimal fix; the current code ships that default but nothing enforces it (see F2).

### F2 — HIGH — Default admin/admin credentials + README-recommended `0.0.0.0` binding

- file:line: `internal/api/web.go:60-62`, `cmd/jobd/main.go:65`, `README.md:157,159-160`
- Evidence: web.go:61 — `return envDefault("JOBD_WEB_USER", "admin"), envDefault("JOBD_WEB_PASS", "admin")`. main.go:65 — `addr := fs.String("addr", "127.0.0.1:7677", ...)`. README.md:157 — `GPUJOBD_TRANSPORT=ssh ./jobd serve --addr 0.0.0.0:7677`; line 159-160 documents admin/admin as the expected login. Commit 0614b31 added a docs warning only — no code mitigation.
- Assessment: the loopback **default** is safe, but the mitigation is documentation-only: the README actively instructs `0.0.0.0` and simultaneously says login is admin/admin, so following the docs verbatim exposes an admin/admin-protected dashboard — and per F1, not even that, since `/v1` bypasses the login. There is no startup guard, no forced-credential-set check when binding non-loopback, no password-hashing (plain string compare against env is fine for a LAN tool, but there is no lockout/rate limit either — see F5).
- Fix shape: when `--addr` binds a non-loopback host, refuse to start (or warn loudly) unless `JOBD_WEB_PASS` was explicitly set; pair with F1's token gate.

### F3 — HIGH — `lint_override` is an unauthenticated request field: the CRITICAL vram lint is bypassable by any API/MCP caller by design

- file:line: `internal/api/server.go:171` (field), `internal/api/service.go:291-294` (enforcement), `internal/mcp/mcp.go:454` (MCP schema advertises it)
- Evidence: server.go:171 — `LintOverride bool \`json:"lint_override"\`` decoded straight from the public POST /v1/jobs body; service.go:292 — `if findings.HasCritical() && !req.LintOverride {`. There is no operator role, no second factor, no env gate: any unauthenticated submitter (per F1) sends `"lint_override": true` and the CRITICAL model-size reject is skipped. The MCP `job_submit` schema (mcp.go:454) documents the bypass to every LLM client. The bypass IS audited (service.go:347-356 records a `store_decision {action:'lint'}` event), but the audit event is only visible after the fact and the job still runs.
- Impact: the incident the lint exists to prevent (jobs 259/261: 44GB GGUF onto a 32GB V100, wasted queue slot) is one boolean away for any client, human or agent; combined with F1 the "CRITICAL 400" gate is advisory only.
- Fix shape: make lint_override require an operator credential (the JOBD_WEB/JOBD_API token, or a separate `JOBD_LINT_OVERRIDE=1` env the broker operator sets), or require it as a CLI-flag-only path (CLI holds the flag; API rejects the body field unless the request is authenticated as operator).

### F4 — HIGH — notify_url is an unauthenticated SSRF primitive against the broker's network

- file:line: `internal/api/service.go:235-243` (resolution), `internal/api/notify.go:54-69` (validation), `notify.go:152` (POST)
- Evidence: notify.go:62-67 validates only scheme (http/https) and non-empty host. No check on host identity: `http://127.0.0.1:7677/v1/...`, `http://169.254.169.254/...` (cloud metadata), `http://10.x.x.x/...` all pass. Any job submitter (unauthenticated per F1) sets `notify_url` and the broker POSTs a JSON body to it every 5s (notify.go:34) for up to 5 attempts (notify.go:37) — an internal port scanner / request forger. The payload (notify.go:72-80) also echoes `Signature` and `Submitter`, leaking fleet metadata to whatever URL the submitter chose. There is no per-target rate limit beyond the 5-attempt budget, and a redirect (http.Client follows up to 10 by default) can hop scheme/host post-validation.
- Impact: broker becomes an SSRF proxy into its LAN/localhost; combined with F1 (the broker's own `/v1` API is open), a submitter can even make the broker POST to itself.
- Fix shape: resolve the host and deny loopback/RFC1918/link-local/metadata IPs unless `JOBD_NOTIFY_ALLOW_PRIVATE=1`; set `CheckRedirect` to refuse cross-host hops; drop `Signature`/`Submitter` from the payload or move them behind the same opt-in.

### F5 — MEDIUM — No rate limit or lockout on `/login`; 12h sessions, no rotation, cookie lacks `Secure`

- file:line: `internal/api/web.go:223-249` (login), `web.go:240-247` (cookie), `web.go:54` (TTL)
- Evidence: handleLogin does a constant-time compare then mints a session — no attempt counter, no delay, no lockout; `admin/admin` default makes brute force unnecessary, but even with a strong password the endpoint allows unlimited online guessing. The session cookie (web.go:240-247) sets `HttpOnly` + `SameSite=Strict` but **no `Secure` flag** — on an http:// LAN deployment the 12h admin token transits in cleartext and any network observer captures it. Tokens are in-memory (restart logs everyone out — acceptable), 12h idle TTL refreshed on every request (web.go:122) means an active session never expires.
- Impact: credential-stuffing/cleartext-token theft on LAN deployments; a stolen token lives indefinitely while in use.
- Fix shape: add `Secure: true` (SetCookie accepts it; over plain http the browser will drop it — so pair with TLS or document the loopback-only posture), exponential backoff after ~5 failed logins, cap absolute session lifetime (e.g. 24h) in addition to idle TTL.

### F6 — MEDIUM — CSRF posture relies on SameSite=Strict and JSON-only bodies; no CSRF token — acceptable, but fragile

- file:line: `internal/api/web.go:13-16` (design comment), `web.go:194-201` (gate), all handlers decode JSON only
- Evidence: web.go:13-16 — *"every state-changing endpoint takes a JSON body only ... so a cross-site request cannot ride an authenticated session."* This holds today: every POST handler (`server.go:216-328, 516-657`) decodes JSON, and `fetch` with a JSON Content-Type triggers a CORS preflight that cross-origin pages fail. But the protection is incidental — nothing enforces "JSON only": a handler like `actorOf` (server.go:118-127) silently returns `""` on a non-JSON body instead of rejecting, and any future form-encoded mutation endpoint would silently reopen CSRF. SameSite=Strict is browser-enforced only.
- Impact: latent, not currently exploitable; the invariant is unenforced.
- Fix shape: add a tiny middleware on the apiMux (or at least on `/web/api`) that rejects POSTs whose Content-Type is not application/json; keeps the CSRF claim true by construction.

### F7 — MEDIUM — MCP `job_wait` blocks the entire server on one tool call; a slow job stalls every other MCP request

- file:line: `internal/mcp/mcp.go:200-238` (serve loop), `mcp.go:812-862` (waitForJob)
- Evidence: `serve` is single-threaded — one line is read, `s.handle(ctx, ...)` runs to completion, only then is the next line processed (mcp.go:224). `waitForJob` polls in a loop for up to `maxJobWaitTimeoutS` = 3600s (mcp.go:791). While one client waits on a 10-minute job, every other tools/call on the same stdio connection queues behind it — including `job_status` on other jobs. Mitigations present: poll_s floored at 1s (mcp.go:793, 813-815), timeout capped at 3600s, ctx cancellation aborts (mcp.go:855-859), and `timer.Stop()` on the ctx path — **no goroutine leak on disconnect** (the reader goroutine exits when stdin closes / ctx done, mcp.go:202-213). So the leak class is clean; the blocking class is not.
- Impact: head-of-line blocking of the MCP session; an agent that calls job_wait as its last-but-one action effectively freezes the server for the remaining calls.
- Fix shape: run each tools/call in its own goroutine with a mutex-protected stdout writer, or document job_wait as session-exclusive and cap its default far lower (600s default is already long).

### F8 — LOW — MCP server has no auth of its own; `JOBD_TOKEN` is sent but the broker never checks it

- file:line: `internal/mcp/mcp.go:53-64` (JOBD_TOKEN), `mcp.go:261-263` (Bearer header), no consumer in internal/api
- Evidence: mcp.go:63 — `s.token = os.Getenv("JOBD_TOKEN")`; mcp.go:261-263 sets `Authorization: Bearer <token>`. `grep -rn "Authorization\|Header" internal/api` (non-test) returns nothing: the broker ignores the header entirely. The stdio server itself trusts its own stdin (standard for stdio MCP — the launching user already has daemon control via `/v1` anyway, so this adds no *new* privilege), but the token is security theater: clients believe they are authenticating while the broker accepts everyone.
- Impact: misleading; removes any future path to per-client auth without an API change.
- Fix shape: either implement Bearer checking in the API (turning F1's fix into the token gate) or remove JOBD_TOKEN until it does something.

### F9 — LOW — API error passthrough leaks internal error strings (paths, SQL shape) to CLI and web

- file:line: `internal/api/server.go:94-105` (fail), `server.go:222/232/247` (400 with raw err.Error()), `internal/cli/cli.go:159-166` (passthrough), `internal/api/web/app.js:89` (shows `data.error` in toasts)
- Evidence: `fail` maps 500s but passes `msg := err.Error()` verbatim — service-layer errors wrap store errors: `service.go:324` `"api: SubmitJob: %w"`, `service.go:404` `"api: GetJob(%d): %w"`, so a store failure surfaces `api: SubmitJob: ...: sqlite ...` internals (db path, SQL dialect) to any caller — including unauthenticated ones per F1. 380b8f2 deliberately widened this channel (cli.go change: print `{"error":...}` verbatim so the lint CRITICAL message survives). No stack traces or secrets observed in the current messages (Signature is not in errors), so LOW.
- Impact: internal topology detail (paths, hostnames in wrapped errors, e.g. `RegisterHost(%s)` service.go:515) disclosed to unauthenticated clients.
- Fix shape: sanitize at the HTTP boundary — map known error classes to fixed messages, keep the verbose text in server logs only; exempt the lint messages (which are intentional) via a typed error.

### F10 — LOW — `GET /` and any unknown path fall through to an open embedded FileServer over the whole `web/` embed

- file:line: `internal/api/web.go:183-186` + `268-270`, top dispatcher `server.go:69-70`
- Evidence: only four asset paths are registered, but anything not starting `/v1/` or `/web/api/` — e.g. `/whatever` — hits `mux.ServeHTTP`; mux's `"GET /"` pattern (web.go:183) catches it and `serveAsset` runs `wh.static.ServeHTTP` (a `http.FileServer` over the embedded `web/` dir) on the raw path. Today web/ contains only index.html/app.js/style.css/README.md (all intentionally public, README is dev text), so nothing sensitive is exposed — but any future file dropped into internal/api/web/ (a config, a .env backup, debug HTML) is instantly served unauthenticated, and non-GET requests to `/` return 405/404 noise.
- Impact: latent disclosure surface; currently benign.
- Fix shape: route `serveAsset` through an allowlist (exact-name switch on `r.URL.Path`) instead of handing arbitrary paths to FileServer; or strip a sub-FS that excludes README.md.

### F11 — INFO — `logout` does not require the session to exist and cannot be abused (verified clean); SPA XSS posture verified clean

- file:line: `internal/api/web/app.js:8-19, 64-66, 76`
- Evidence: the whole SPA builds DOM via createElement + textContent (`h()` helper, app.js:8-19); `grep innerHTML app.js` only matches the comment claiming it's never used — verified no `innerHTML`/`eval`/`document.cookie`/`localStorage` usage on data paths. Login form posts JSON to `/login` with `credentials: same-origin`. Job fields incl. attacker-influenced strings (commands, host names) render through textContent. No finding; recorded as the positive control for the "ungated SPA shell must not leak data" requirement — the shell contains no data and no secret.

---

## DISCLOSURE

- Read-only audit; no repository files were edited (only this report file was created under .hermes/audits/).
- All findings are from static reading of source + scope diffs; no live daemon was started, no network requests were made against a running broker, and no exploit was executed against real infrastructure. F1/F4 exploitability reasoning is from code path analysis, not a live proof-of-concept.
- The MCP `job_wait` goroutine-leak class was specifically checked and found CLEAN (reader goroutine exits on ctx/EOF; timer stopped on cancel) — F7 reports the separate head-of-line blocking issue, not a leak.
- Redaction check per brief: no masked/`***` literals appear in scope; the `Signature` field (store.Job.Signature) is a job-identity string for duration sampling, not a secret, but its inclusion in webhook payloads (F4) is flagged as metadata leakage.
- Line numbers refer to working tree at HEAD = 22a2ded.
