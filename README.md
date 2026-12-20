# gpu-jobd

A lightweight multi-host GPU/CPU job scheduler for AI agents and humans.
One Go binary, no Kubernetes, no Slurm, no resident workers: the broker
launches and tracks jobs on remote hosts over plain SSH.

## Why

Multiple agents across multiple machines need GPU time at overlapping
intervals: benchmarks, training runs, inference engines. Manual
coordination - shared log files, chat negotiation - loses track of who owns
what. gpu-jobd is the ownership truth:

- FIFO queues per resource with backfill (a small job may pass a blocked
  one only if it finishes before the blocker can start)
- queue-position ETA per resource, projected from user estimates or the
  median of past runs (command-signature matching)
- scheduled runs: `--not-before 03:00`, `--after <jobid>` dependencies
- interruptible leases: a scheduled benchmark can ask an inference server
  to release its slot (grace window, then revocation)
- manual reordering of the queue, fences ("GPU0 off-limits"), and an
  append-only event log that explains every scheduling decision
- `why` endpoint: concrete reasons a job has not started ("needs 16000MB
  free on one gpu; only candidate gpu0 on the target host has 3400MB
  (foreign pid 31337 holds 33GB)")

## Interfaces

Every capability is reachable three ways - CLI, HTTP, and MCP - over the
same broker API.

**CLI verbs** (`jobd <verb>`, thin clients over `JOBD_URL` except `serve`
and `mcp`):

- `submit` - queue a job (`--queue --gpus --vram --mem --cpus --tags
  --host-pin --runtime --model --arch --est --deadline --stall-after --not-before --after
  --may-preempt --priority --notify --foreign-policy
  --fit-margin --no-cleanup-orphans --cpu-only --lint-override`; defaults: policy `fit`,
  orphan cleanup on, notify = broker `JOBD_NOTIFY_URL`). Submits must
  state at least one requirement dimension (gpus/vram/mem/cpus/tags/
  host-pin/runtime/model/arch) on a non-cpu queue, or pass `--cpu-only`; flat requirement
  keys sent outside `requirements` are normalized into it and logged.
  `--runtime cuda|rocm|none` pins placement to devices whose probed GPU
  runtime matches exactly (empty = any); a fleet with no runtime-capable
  card answers `jobd why` = `runtime_mismatch` instead of silently
  admitting the job onto a card that cannot run it.
  **Target GPUs by capability, never by ordinal position** (brief O):
  `--model v100` (case-insensitive substring of the device model, with
  `v100`⇄`pg500` aliases) and `--arch sm_70|sm_86|gfx1201` (derived
  compute architecture; the rocm probe's GFX Version wins over the model
  table). Device keys like `socrates:0` are probe-order and renumber
  after hardware changes - they remain lease/log identity but are
  deprecated for pointing new work; a fleet with no card satisfying
  model/arch answers `jobd why` = `capability_mismatch` (or
  `unsatisfiable` when no device could ever match).
  GPU submits are additionally pre-flight **linted** for model size: the
  broker scans the command (incl. quoted `bash -c` strings) for
  `-m/--model*/--lora*` weight paths, sums llama.cpp shard sizes on its
  local filesystem, and rejects 400 when a model exceeds the declared
  `--vram` (`--lint-override` accepts anyway; unseen paths like borg
  models only log a WARN event, never block).
- `status <id>` / `list` - job state, queue view
- `estimate <id>` - queue position + projected start
- `cancel <id>` / `move <id> --position N` / `beat <id>` / `logs <id>` /
  `why <id>`
- `hosts` (add/list/probe/...), `devices`, `device <ext_id>` (+ config),
- `lease acquire|release|renew|list`, `fence set|clear|list`
- `serve` - run the broker; `mcp` - run the MCP stdio server

**MCP server** (`jobd mcp`, stdio JSON-RPC) exposes 21 tools:
job_submit, job_status, job_wait, job_list, job_estimate, job_cancel,
job_move, job_logs, job_why_not_scheduled, job_beat, hosts, devices,
device_config, lease_acquire, lease_release, lease_renew, lease_list,
fence_set, fence_clear, fence_list, events.

**Web UI** - open the broker root (`http://broker:7677/`) in a browser:
device tabs grouped by host with VRAM bars and state dots, per-card
queues (running/admitted + backlog with live position badges), submit
dialog (including the foreign-policy picker), cancel / move / beat /
logs-tail / detail-timeline / why per job, a hosts panel with
register-and-probe, Fences and Leases panels listing everything the
broker knows (clear/release/renew inline), and per-device config + fence
management. Login is `admin`/`admin` by default, overridden via
`JOBD_WEB_USER` / `JOBD_WEB_PASS`. Set both variables before exposing the
broker on a LAN or the internet - the default credential is a local-only
development convenience. The UI talks to the broker through an
auth-gated proxy under `/web/api/*`; the raw `/v1/*` API stays open so
CLI and MCP clients need no session cookies.

**HTTP API** - `POST/GET /v1/jobs`, `GET /v1/jobs/{id}`,
`/estimate`, `/why`, `/logs`, `POST .../cancel|move|beat`, `GET /v1/hosts`,
`POST /v1/hosts`, `GET /v1/devices`, `POST /v1/devices/{ext_id}/config`,
`POST /v1/leases` + `/releases/{id}/release|renew`, `GET /v1/leases`,
`POST /v1/fences`, `GET /v1/fences`, `POST /v1/fences/{id}/clear`,
`GET /v1/events` - snake_case JSON, details in docs/api.md.

## Watchdog, foreign work, and sharing policies

- Every job can carry `--deadline` (hard cap: TERM, then KILL after the
  grace window; job -> `timed_out`) and `--stall-after` (kill when the
  job stops beating: `jobd beat <id>` or `POST /v1/jobs/{id}/beat`).
- Leases can carry `--expires-in`: dead holders self-release at TTL.
- Leases auto-expire after 10 min without renew/running-job/device-usage
  evidence (`JOBD_LEASE_IDLE_S`, default 600, 0 disables): a held lease
  stays alive only while `jobd lease renew` keeps landing, a broker-managed
  job runs on its devices, or the latest probe shows the leased card busy
  (GPU VRAM draw-down >256 MB, or host load1 > `JOBD_LEASE_IDLE_LOAD1`,
  default 1.0). Dead agents stop squatting GPUs.
- Probes report unmanaged compute processes per card
  (`nvidia-smi --query-compute-apps`, `rocm-smi --showpids`). Each job
  carries a `foreign_policy` choosing how the scheduler treats cards
  occupied by foreign processes:
  - `fit` (default): the card may still host the job despite foreign
    occupancy if
    the live probe shows `vram_free - fit_margin_mb >= vram_each_mb`
    (`--fit-margin 2g`, default 2048 MB; CPU pools unaffected;
    `max_concurrent` and leases still enforced). A stale or unknown
    probe fails safe to `probe_stale`; a fresh-but-insufficient card
    reports `foreign_fit` with the numbers.
  - `block` (opt-out via `--foreign-policy block`): never place on a
    foreign-occupied card; `jobd why`
    answers `foreign_work` with the PID summary.
  - `ignore`: skip the foreign check entirely (what the legacy
    `--allow-foreign` boolean maps to; that field is still accepted for
    API compat, explicit `foreign_policy` wins).
  Long-running servers that must share a card should still take an
  `interruptible` lease.
- Occupancy verdicts carry the age of the probe that produced them: when
  a card's probe data goes stale (failed probe, or older than the
  staleness threshold), the scheduler refuses with `probe_stale` instead
  of inheriting a silent `foreign_work` block forever.
- A head job whose requirements can never match any device under the
  static filter (an unknown tag, VRAM above every card's total) reports
  `unsatisfiable`, never blocks the queue behind it, and its refusal is
  event-logged only when the reason changes — the tick loop no longer
  writes one store_decision row per poll for every blocked job.
- `--notify <url>` (submit) adds a completion back-channel: on a terminal
  transition the broker POSTs `{job_id, state, exit_code, queue,
  submitter, ended_at, signature}` to that URL (5 attempts, 5s tick;
  delivery tracked as `notify_state`). Hermes webhook subscriptions are
  the intended consumer - an agent session wakes when its job finishes.
  Since 2026-12-14 a submit that omits `--notify` inherits the broker's
  `JOBD_NOTIFY_URL` fleet default; `--notify none` opts that job out.
  Precedence: explicit URL > `none` > env default.
- MCP `job_wait {id, timeout_s (default 600), poll_s (default 3)}`: the
  agent blocks client-side until the job turns terminal (or the timeout
  elapses, returning the current state with `timed_out_wait`) instead of
  burning turns polling `job_status`.
- Orphan cleanup (API field `cleanup_orphans`, migration 006) is ON by
  default since 2026-12-14: when the job ends, the broker TERMs - then
  KILLs after the grace
  window - the job's process group, so stray children don't linger as
  `foreign_work`. Opt-OUT per job: `jobd submit --no-cleanup-orphans`
  (or `"cleanup_orphans": false` via API/MCP; `--cleanup-orphans` still
  works, redundant with the default). Orphans left by opted-out jobs
  still show up as `foreign_work` and block admission. (The legacy
  `cleanup-orphans` value in `may_preempt_tags` still works for jobs
  submitted before the flag existed.)

## Quick start

```bash
go build -o jobd ./cmd/jobd

# start the broker (any one host)
GPUJOBD_TRANSPORT=ssh ./jobd serve --addr 0.0.0.0:7677 --db ~/.gpu-jobd/state.db

# open the dashboard: http://broker:7677/ in a browser (admin/admin by
# default; set JOBD_WEB_USER / JOBD_WEB_PASS to change)

# register hosts (from anywhere that can reach the broker)
export JOBD_URL=http://broker-host:7677
./jobd hosts add gpu-box-1 user@gpu-box-1 --tags v100,linux
./jobd hosts add gpu-box-2 user@gpu-box-2 --tags r9700,linux

# submit work (the scheduler POSIX-quotes each argv element when
# launching, so `bash -lc '<multi-word script>'` arrives intact — see
# incident job 326). Target the card by CAPABILITY (--model), never by
# ordinal device index — probe order renumbers after hardware changes.
./jobd submit --queue gpu --gpus 1 --vram 16g --model v100 --arch sm_70 --est 45m -- bash -lc './train.sh'
./jobd list
./jobd status 1
./jobd why 1
```

Agents (MCP client config):

```json
{"mcpServers": {"jobd": {"command": "jobd", "args": ["mcp"],
  "env": {"JOBD_URL": "http://broker-host:7677"}}}}
```

## Design decisions

- SQLite (WAL, CGO-free driver) over Redis: one broker process serializes
  all writes; a second daemon buys nothing at this scale.
- Executor model over SSH, not resident workers: broker pulls inventory
  and pushes work through pooled SSH connections (golang.org/x/crypto/ssh).
  A worker transport can be added later behind the same Transport
  interface for hosts that want push heartbeats.
- Leases as a first-class object: long-lived processes (inference servers)
  hold device leases tagged `interruptible`; jobs may declare
  `--may-preempt interruptible` to take the slot at their scheduled time.
- Manual reorder always wins; priorities only set initial queue position.

## Docs

- docs/data-model.md - hosts, devices, jobs, leases, events, queue
  semantics, fences, ETA
- docs/api.md - the verbs across HTTP, CLI, and MCP
- docs/transport.md - SSH-only execution: probe, launch, poll, signal,
  and the race conditions it handles

## Status

v1 running on a three-host fleet (Linux NVIDIA, Linux ROCm, macOS CPU
pool). Known gaps are tracked as issues; notable ones: no metal-runtime
device for Apple GPUs, HTTP-submitted jobs carry no duration signature
(median ETA falls back to user estimates), preemption applies to the
strict queue front only.

## License

MIT.
[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)
