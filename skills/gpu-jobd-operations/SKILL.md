---
name: gpu-jobd-operations
description: Use when submitting, leasing, or debugging gpu-jobd jobs on the live multi-host GPU fleet (broker at 10.9.8.72:7677) — operating procedures, gotchas, and failure playbooks.
metadata:
  hermes:
    tags: [gpu-jobd, fleet, scheduler, operations]
---

# gpu-jobd fleet operations

Operate the jobd broker on this fleet: socrates (CUDA: 3090/V100/3060),
borg (ROCm: R9700/8060S igpu), gala (CPU pool). One broker, three surfaces
(CLI / MCP / HTTP), same verbs.

**When NOT to use:** developing jobd itself — read `docs/api.md`,
`docs/data-model.md`, `docs/transport.md` and `plans/` in the repo instead.
This skill is for *using* the fleet.

## Setup

```bash
export JOBD_URL=http://10.9.8.72:7677          # required for every CLI verb
CLI: /Users/caimlas/bin/jobd                   # verbs: submit status list estimate cancel beat move logs hosts devices device why lease fence
MCP: jobd mcp (stdio, env JOBD_URL)            # 21 tools — see "Surfaces"
Web UI: http://10.9.8.72:7677/  (admin/admin — LAN-only default, do not expose)
```

Sanity-check fleet state first (all read-only, always safe):
`jobd hosts`, `jobd devices`, `jobd list --state queued`, `jobd lease list`,
`jobd fence list --state active`.

## 1. Core loop: submit -> wait -> diagnose

```bash
jobd submit --queue gpu --gpus 1 --vram 16g --runtime cuda \
  --host-pin socrates --est 45m --deadline 2h --stall-after 15m \
  -- bash -lc './run_eval.sh'
```

- **MCP path:** `job_submit` then `job_wait {id, timeout_s}` — it blocks
  client-side (default 600s, max 3600) until the job is terminal or the wait
  times out (`timed_out_wait: true` is a normal result, re-wait). Do **not**
  poll `job_status` in a loop from an agent; use `job_wait`, or
  `--notify <webhook-url>` and wake on the POST.
- **CLI path:** submit returns the id; check `jobd status <id>`,
  `jobd estimate <id>` (queue position + blockers + projected start).
  Long-running jobs should `jobd beat <id>` periodically if they carry
  `--stall-after` (a beat resets the stall watchdog).
- Failure/queue diagnosis: `jobd why <id>` first, then `jobd logs <id>
  [--follow]`. See §6.
- Every mutating call takes `--actor <your-session-id>` — pass it; it lands
  in the event log and is the only way to attribute actions across agents.

### Requirement validation rules (learned the hard way)

- **State at least one dimension** (gpus/vram/mem/cpus/tags/host-pin/runtime)
  on a non-cpu queue or you get a 400 (`requirements are all zero...`).
  `--cpu-only` is the deliberate validation bypass (not stored on the job).
- **Nested vs flat (via raw HTTP):** CLI always nests, so this only bites
  raw `POST /v1/jobs` callers. Flat requirement keys *alone* are currently
  **lifted** into `requirements` and the submit is accepted with a
  `normalized/flat_requirements` event — but do not rely on this: it was
  added after incident job 214 (flat keys silently decoded to zero reqs).
  A flat key **alongside** a `requirements` object is a hard 400. Author
  payloads fully nested.
- GPU submits are **model-size linted**: the broker scans the command for
  `-m/--model*/--lora*` weight paths (incl. inside quoted `bash -c` strings;
  llama.cpp shards summed) and rejects 400 when the model exceeds declared
  `--vram` (`raise --vram to >= N+2048MB`). `--lint-override` accepts
  anyway — only knowingly (it means you accept the OOM risk or the size
  math is wrong). Unseen paths (e.g. borg-only models) log a WARN, never block.

## 2. Device targeting: capabilities, NOT ordinals

- Prefer `--runtime cuda|rocm|none` + `--vram` + `--cpus`/`--mem`. The
  scheduler picks the card; you state what you need.
- Pin by **host name** (`--host-pin socrates`) — names are stable.
- **Loud warning:** device `ext_id`s (`socrates:0`, `borg:card0`) are
  **probe-order assignments**. Ordinals renumber when hardware changes
  (a card added/removed/re-enumerated shifts the numbers). Today
  `socrates:1` is the V100 — after a hardware change it may not be.
  Never hard-code `socrates:0` in scripts/agents expecting a specific GPU;
  target by runtime + vram + tags (`--tags 3090` etc. — tags ARE operator
  labels, stable per device, set via `jobd device config`).
- Leases, fences, and job records (`device_ids`) still **reference ext_id**
  — when you acquire a lease or read `why`, the ext_id names a card as of
  that probe generation. Re-check `jobd devices` before reusing an ext_id
  from an old session/log.
- `--tags` are for **operator labels** (`3090`, `sm_86`, `igpu`), not
  capabilities. Tagging `--tags cuda` when no device carries that label
  makes the job **unsatisfiable** forever (§4) — capability filtering is
  `--runtime`'s job.
- Capability note: `--model`/`--arch` submit flags were in flight at
  authoring time and are **not yet** in `jobd submit --help`. Re-check
  `jobd submit --help` before assuming model-name targeting doesn't exist;
  until then use `--runtime` + `--tags <model-tag>` (device tags currently
  include `3090`, `v100`, `3060`, `r9700`, `gfx1151`, `sm_86`, `sm_70`).

## 3. Lease discipline (interactive sessions)

Batch/benchmark cells should be **jobs** (`job_submit`), not leases.
Leases are for holding a card outside a broker-managed job (interactive
debug, a server you launch yourself).

```bash
L=$(jobd lease acquire --holder my-session --devices socrates:1 \
      --expires-in 2h --tag debug -j)   # -> lease id
# ...work...
jobd lease renew <id>     # keepalive, at least every 10 min
jobd lease release <id>
```

- **Always pass `--expires-in`.** An unbounded lease is a squat risk.
- **Idle auto-expiry is 10 min** (`JOBD_LEASE_IDLE_S`, default 600). A held
  lease survives only with *evidence* of activity: a `lease renew` landing,
  a broker-managed job running on the leased devices, or probe-visible
  device usage (GPU VRAM draw-down >256 MB, or host load1 >1.0). A thinking
  human at a terminal with an idle card **loses the lease** — renew
  deliberately, or run a keeper.
- Pattern: **acquire → check (`jobd lease list --state held`) → work →
  release**, even if you think you're the only one. Other agents' sessions
  die and their leases expire out from under them; check you still hold it
  before assuming the card is yours.
- For long-runners sharing a card (inference servers), tag the lease
  `interruptible` so scheduled jobs with `--may-preempt interruptible` can
  reclaim the slot.
- Dead-man's switch evidence from this fleet: lease #28 (`gh109-fix`)
  expired mid-work; #37 (`idle-canary`) expired 31 s after acquire with no
  evidence — the sweep works, plan around it.

## 4. Occupancy, foreign work, and fences

Every card is probed for **foreign** (non-broker) compute processes
(`nvidia-smi --query-compute-apps` / `rocm-smi --showpids`). Each job
carries a `foreign_policy`:

| policy | behavior |
|---|---|
| `fit` (default) | share the foreign-occupied card if live `vram_free - fit_margin >= vram_each_mb` and probe is fresh; else `foreign_fit` refusal. `max_concurrent` and leases still bind. |
| `block` (`--foreign-policy block`) | refuse foreign-occupied cards entirely (`why: foreign_work`) |
| `ignore` (`--foreign-policy ignore`, legacy `--allow-foreign`) | skip the check — you're gambling on co-tenancy |

- `--fit-margin 2g` (default 2048 MB) is the safety buffer under live free.
- Stale/failed probe ⇒ fail-safe `probe_stale` refusal under all policies
  except `ignore`. Fix: check `jobd hosts` / the AGE column in `jobd
  devices`; a host whose probe is failing shows stale.
- **Fences** are admin holds — `why: fenced`, no policy bypasses them:
  `jobd fence socrates:0 --reason "lane-7 exclusive" --until 18:00`,
  `jobd fence list`, `jobd fence clear <id>`. Use for hardware experiments
  or parking a broken card; do not leave fences without `--until`.
- A head-of-queue job that can never run (`unsatisfiable`, foreign-blocked,
  runtime-mismatched) does **not** starve the queue — later jobs backfill
  around it. So "why hasn't MY job started" ≠ "why is the queue empty".
  Full why-reason table + operational meaning: `references/why-reasons.md`.

## 5. Watchdog defaults

- **Orphan cleanup is ON by default** (since 2026-12-14): at job exit the
  broker TERMs then KILLs the job's process group (verified live:
  `group_cleanup` term→kill events ~11 s apart on job 422). Rationale:
  daemonized children would linger as `foreign_work` and block the card.
  - If your job *intends* to leave a server running (e.g. start llama-server,
    exit 0), either keep it in the process group (it dies with the job —
    usually right; lease instead for persistence) or submit
    `--no-cleanup-orphans` **knowingly**: your strays then show up as
    `foreign_work` on that card and block admission until someone kills them.
  - `--cleanup-orphans` is a legacy no-op (redundant with the default).
- `--deadline 2h`: hard runtime cap; past it the watchdog TERM/KILLs and the
  job goes `timed_out`. Set it on every real job.
- `--stall-after 15m`: no `beat` within the window ⇒ TERM/KILL. Beat from
  inside the job (`jobd beat <id>` is cheap) or accept the kill.
- `--notify <url>`: terminal-state webhook (Hermes webhook subscriptions are
  the intended consumer). Omitting it inherits the broker's
  `JOBD_NOTIFY_URL` fleet default — pass `--notify none` to opt out
  (e.g. smoke tests) or your session gets woken by unrelated completions.
  Precedence: explicit URL > `none` > env default.

## 6. Failure playbook

1. **Not started?** `jobd why <id>` → match the reason against
   `references/why-reasons.md` and act (most reasons mean *fix your
   requirements*, not *wait*). `why` is empty on terminal jobs — it only
   answers for queued/running.
2. **Failed / weird output?** `jobd logs <id> [--follow]` (offset
   resumption: `--offset N`). Logs live on the target host
   (`~/.gpu-jobd/logs/<id>.log`) streamed over SSH.
3. **`state=done`, exit 0, instant, near-empty log** → the command lied or
   no-op'd. `bash -lc '...'` *appearing* to succeed while producing nothing
   was the old argv-join bug (fixed — the scheduler POSIX-quotes each argv
   element; incident job 326); still: **verify an output marker in the
   log**, never trust exit 0 alone.
4. **Done but OOM / crashed load** → vram under-declaration. The lint now
   rejects `model > --vram` at submit (§1), so if you bypassed with
   `--lint-override`, undo that and raise `--vram`.
5. **`SQLITE_BUSY` anywhere** → should no longer happen; treat it as a
   broker bug, capture `jobd status <id> --json` + broker journal (§7) and
   report — don't paper over with retries.
6. **Queue "stuck" drill** → §9 case C.

## 7. Broker health / debug wedges

The broker runs on **socrates** as a systemd *user* unit:

```bash
ssh socrates systemctl --user status jobd          # unit state
ssh socrates journalctl --user -u jobd -n 100      # scheduler loop, refusals, panics
```

- **NEVER `pkill`/`killall` a broad `jobd` pattern.** Every agent's
  `jobd mcp` stdio subprocess matches, and you silently kill sibling
  sessions (documented incident 2026-12-12: `pkill -9 -f jobd` → another
  agent lost its stdio subprocess). The broker is killed **only** via its
  unit: `systemctl --user restart jobd` — and only when you own the fix,
  since it drops all agent MCP sessions too.
- Client binaries update via `~/.gpu-jobd/redeploy-safely.sh` (stop-via-unit,
  `.new` + atomic `mv` swap to dodge ETXTBSY). Read it for the discipline;
  do not run it casually mid-fleet-activity.
- If `jobd` CLI 400s/hangs: `curl -s $JOBD_URL/v1/hosts` distinguishes
  broker-down from client-arg problems. The raw `/v1/*` API is unauthenticated
  by design (LAN trust); only the web UI needs `admin`/`admin`.

## 8. Surfaces

- **CLI** (this doc's verbs; add `--json` to anything for parsing;
  `jobd list --queue gpu --state queued` filters).
- **MCP** (`jobd mcp`, 21 tools): job_submit, job_status, **job_wait**,
  job_list, job_estimate, job_cancel, job_move, job_logs,
  job_why_not_scheduled, job_beat, hosts, devices, device_config,
  lease_acquire, lease_release, **lease_renew**, **lease_list**,
  fence_set, fence_clear, **fence_list**, events. `job_wait` +
  `lease_*` + `fence_list` are the ones agents forget to use.
- **HTTP** `/v1/...` — snake_case JSON; full inventory in `docs/api.md`.
  `GET /v1/events` requires `entity_type` + `entity_id` params.
- Full CLI flag inventory: `references/flag-inventory.md`.

## 9. Worked examples

### A. CUDA eval cell (fire-and-forget batch)

```bash
export JOBD_URL=http://10.9.8.72:7677
jobd submit --queue gpu --gpus 1 --vram 20g --runtime cuda \
  --host-pin socrates --est 30m --deadline 90m --stall-after 10m \
  --submitter "hermes-$SESSION" --actor "hermes-$SESSION" \
  --notify none -- bash -lc 'cd ~/evals && ./cell.sh q4f-3090 | tee -a $JOBD_LOG_MARKER'
# then: jobd estimate <id>   (or MCP job_wait)   on failure: jobd why <id>; jobd logs <id>
```

MCP equivalent: `job_submit {queue:"gpu", requirements:{gpus:1,
vram_each_mb:20000, runtime:"cuda"}, host_pin:"socrates",
est_duration_s:1800, deadline_s:5400, command:[...]}` then
`job_wait {id: <returned>}`.

### B. Interactive lease session

```bash
jobd devices                                  # pick a free card BY STATE, not habit
jobd lease acquire --holder "hermes-$SESSION" --devices borg:card0 \
  --expires-in 2h --tag probe-work --json    # -> {"id": 44, ...}
# work on the card; every <10 min idle gap: jobd lease renew 44
jobd lease release 44                         # ALWAYS, even on error paths
```

Do not `kill` the broker's running jobs to "free" a leased card; cancel via
`jobd cancel <id>` so the scheduler records it.

### C. "Why is my queue stuck" drill (read-only, safe)

```bash
jobd list --state queued          # who's at the head?
jobd why <head-id>                # the head's reason decides the response:
```

- head = `unsatisfiable` (real fleet example, job 328: `--tags cuda` +
  `--host-pin socrates` — no device carries a `cuda` *label*; runtimes are
  `[cuda]`): it is permanently stuck but **never blocks others** (backfill
  flows around it). The head isn't your problem; check *your* job's why.
  Cancel/fix it: swap the tag request for `--runtime cuda`.
- head = `blocked_by_lease`: `jobd lease list --state held` → find the
  holder, check its `last_activity`/expiry; a holder gone quiet >10 min
  self-expires. Ping the holder (its lease tags carry the holder session
  name) rather than force-releasing.
- head = `foreign_work` / `probe_stale` / `foreign_fit`: cards are busy or
  data suspect → `jobd hosts` to see if a probe died; otherwise resubmit
  with a lower `--vram`/`--fit-margin`, or `--foreign-policy fit` and wait
  for the foreign holder to exit.
- head = `fenced`: `jobd fence list --state active`, read the reason — a
  fence is deliberate; talk to the actor named on it, don't clear it.
- head = `no_fit` with a running `blocker` in `jobd estimate`: normal
  contention; the ETA (`jobd estimate <id>`) is your friend.
- All cards idle, your job queued, reason `no_fit`: requirements lie
  (e.g. `--vram 50g` on a 32 GB fleet = `unsatisfiable`-adjacent; `--gpus 2`
  host-pinned to a 1-free-card host). Re-state the requirement honestly.

## Quick pitfall checklist

- Forgot `export JOBD_URL` → connection error to wrong/absent broker.
- Reused an ext_id from last week's log for a *specific* GPU → verify with `jobd devices` first (§2).
- `--tags cuda`-style capability tags → `unsatisfiable` (§2/§4).
- Lease with no `--expires-in` and no renew loop → expires under you (§3).
- Server-daemonizing job without `--no-cleanup-orphans` → child killed at exit (§5, usually desired).
- `pkill -f jobd` → you just killed everyone's MCP (§7, never).
- Trusting exit-0 with empty logs → grep for a success marker (§6.3).
