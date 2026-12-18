# Data model

All state lives in SQLite (WAL mode) in one broker process. Timestamps are
Unix seconds UTC; the CLI and API render local time for humans.

## Entities

### host

A machine reachable over SSH. The broker pulls inventory from it; there is
no resident worker.

| field | notes |
|---|---|
| id | stable name, e.g. `gpu-box-1` |
| ssh_target | user@host (or host alias), port |
| tags | arch, os, location, any label used for placement |
| probe_interval_s | per-host override of the global default |
| state | up, unreachable, draining, retired |
| last_probe_at | inventory freshness |
| load1 | 1-minute load average from the latest probe (migration 008); null when the probe did not report one — feeds cpu_pool lease-activity evidence |
| last_load_at | unix s UTC of the load1 stamp |

### device

One GPU (or iGPU) or a CPU/mem pool on a host. Devices are the schedulable
units; jobs never address raw hosts.

| field | notes |
|---|---|
| id | `host:gpu0`, `host:cpu` — **probe-order, NOT stable across hardware changes** (the socrates renumbering: the 3090 became `socrates:0` after a swap). Remains the identity for leases/fences/job device_ids, but jobs target by capability (model/arch), never by ordinal position — see the selection model below |
| kind | gpu, cpu_pool |
| model | e.g. `V100`, `RTX 3060`, `R9700 (gfx1201)` |
| runtime | cuda, rocm, metal, none |
| vram_total_mb / vram_free_mb | gpu only, from probe |
| cpu_cores, mem_total_mb | cpu pool |
| tags | operator labels PLUS probe-owned auto-tags (below) |
| foreign_occupied | true when a probe saw compute processes jobd did not launch |
| foreign_pid_summary | compact list of those pids (name + MB), shown by `why` |
| last_probe_at | unix s UTC of the last successful probe; null if never probed |
| state | ok, unknown, error, stale (stale = the host's last probe failed; occupancy data suspect) |

Device auto-tags (brief O): at every register/probe the scheduler writes
`arch:<x>` (the compute architecture — the rocm probe's `GFX Version`
when reported, else derived from the model table), `runtime:<rt>`, and
`model:<slug>` into the device tags column. These are probe-owned: a
re-probe replaces any existing `arch:`/`runtime:`/`model:` tags and
never touches the operator's free-form labels (`device config --tags`
keeps working; a removed auto-tag simply reappears on the next probe).
`requirements.arch` matches the `arch:<x>` capability, surfaced in the
`jobd devices` CAP column.

Freshness rules: a `foreign_occupied` verdict is only trusted while the
device's probe data is fresh (age <= the scheduler's `StaleProbeS`
threshold). Once the data goes stale, the scheduler refuses new jobs on
that card with reason `probe_stale` (age in the detail) instead of
letting a stale `foreign_work` mark block admission indefinitely - a
fail-safe refusal that is explicitly labeled, never a silent
`foreign_work` block forever. Staleness refuses fail-safe under every
`foreign_policy` except `ignore`, which skips the check entirely.
Estimate/backfill treat fit-admitted jobs normally: foreign occupancy is
already netted out of `vram_free_mb` by the probe.

### job

| field | notes |
|---|---|
| id | broker-assigned, monotonic |
| idempotency_key | client-supplied; duplicate submits return the original job |
| queue | resource selector (see selection below) |
| requirements | gpus, vram_each_mb, mem_mb, cpus, tags, host pin, runtime (`""` = any; `cuda`/`rocm`/`none` exact-match the device runtime; see selection below), model (`""` = any; case-insensitive device-model substring, e.g. `3090`, alias-mapped `v100`⇄`pg500`), arch (`""` = any; compute architecture, e.g. `sm_86`/`sm_70`/`gfx1201`, matched against the derived `arch:` auto-tag; unknown-model devices never match) (brief O capability targeting; legacy `allow_foreign` still accepted on the wire; see foreign_policy) |
| foreign_policy | `block`, `fit` (default), `ignore` (migration 007): how fresh foreign compute occupancy on a card gates admission. Default changed 2026-12-14: an unset policy resolves to `fit` in `store.CreateJob` (the DB column default stays `block` for rebuilt pre-007 rows; explicit values always honored). block: refuse (`foreign_work`). fit: admit when live `vram_free_mb - fit_margin_mb >= vram_each_mb` and the probe is fresh (stale/unknown still refuses `probe_stale`; insufficient headroom refuses `foreign_fit`); leases and `max_concurrent` still bind. ignore: skip the foreign check (what legacy `allow_foreign=true` maps to). Legacy mapping at CREATE time: `allow_foreign=true` => `ignore` when the request has no `foreign_policy` (takes precedence over the fit default); an explicit policy wins when both are provided |
| fit_margin_mb | safety margin (MB, default 2048) subtracted from live free VRAM by policy `fit` |
| command | argv or shell string to run via transport |
| submitter | agent session id or user name |
| priority | class; sets initial queue position only |
| est_duration_s | user estimate; replaced by signature median once history exists |
| not_before | earliest start time (UTC); job holds position but cannot start earlier |
| depends_on | job id; this job starts only after that one reaches a terminal state |
| may_preempt_tags | e.g. `interruptible`; when at queue front and due, holder is asked to release. Legacy note: the value `cleanup-orphans` used to be the orphan-cleanup opt-in convention; it is still accepted and honored on old rows but superseded by the `cleanup_orphans` column |
| cleanup_orphans | 0 or 1 (migration 006): after the job's wrapper exits, the broker TERM/KILLs its process group so stray children don't linger as `foreign_work`; ON by default since 2026-12-14 (API layer resolves an absent request field to true; the DB column default stays 0 for raw/legacy rows), per-job opt-out via explicit false |
| deadline_s | hard cap; expiry -> TERM, grace, KILL -> state `timed_out` |
| stall_after_s | inactivity cap: no `beat`/started activity for this long -> same TERM/KILL escalation -> `timed_out` |
| last_beat_at | last heartbeat time (POST /v1/jobs/{id}/beat or `jobd beat`) |
| notify_url | back-channel; on a terminal transition the broker POSTs the completion payload here (see "Terminal notification" below). Since 2026-12-14 an unset request value inherits the broker's `JOBD_NOTIFY_URL` fleet default; the sentinel `none` opts a job out (persisted empty). Precedence: explicit URL > `none` > env default |
| notify_state | pending, sent, failed - delivery status of the terminal notification (jobs without notify_url leave it unset) |
| state | queued, admitted, running, done, failed, canceled, preempted, timed_out |
| host_id, device_ids | filled at admission |
| remote_pid | from detached SSH launch |
| log_path | on-target path, read back over SSH |
| exit_code, started_at, ended_at | actuals; feed the signature history |
| signature | normalized command fingerprint for ETA medians |

#### Terminal notification

A job with `notify_url` set gets a push on completion instead of forcing
pollers. On any terminal transition (`done`, `failed`, `canceled`,
`preempted`, `timed_out`) the broker POSTs
`{job_id, state, exit_code, queue, submitter, ended_at, signature}` to
`notify_url`, with delivery tracked in `notify_state`
(`pending -> sent`, or `failed`). Delivery retries up to 5 attempts on a
5-second tick; a URL that never accepts the payload ends `failed` and the
event log records it - the job's terminal state is authoritative
regardless of notification outcome. Consumers wire in via Hermes webhook
subscriptions: an agent session can wake on its job finishing rather than
burning turns on `job_status`/`job_wait`.

### lease

A resource hold. Used internally for running jobs and available as a
standalone primitive (an inference-server slot is a lease with tag
`interruptible`).

| field | notes |
|---|---|
| id | |
| holder | job id or agent session id |
| device_ids | held resources |
| tags | `interruptible` marks preemptible-by-request holds |
| expires_at | optional TTL; PollOnce sweeps `held` leases past TTL to `expired` (dead holders self-release) |
| last_activity_at | unix s UTC of the newest activity evidence (migration 008); stamped at acquire, refreshed by the scheduler sweep and by renew |
| acquired_at, released_at | |
| state | held, released, revoked, expired |

Activity rules (brief T): a held lease must keep showing evidence of
work or it auto-expires to `expired` (audited as a `store_decision`
`{action:"lease_expired", reason:"idle", lease, idle_s}`). Evidence is
ANY of:

1. an explicit renew (`POST /v1/leases/{id}/renew` - the keepalive;
   stamps `last_activity_at = now`);
2. a running job on the broker whose `device_ids` intersect the lease's
   devices;
3. real usage on a leased device at the latest probe: a GPU showing a
   VRAM draw-down below `vram_total_mb - IdleVRAMMarginMB` (default
   256 MB), or a `cpu_pool` whose host `load1` exceeds `IdleLoad1`
   (default 1.0). Host load lands via migration 008
   (`host.load1` / `host.last_load_at`, -1/NULL when the probe did not
   report one).

Window: scheduler `Options.LeaseIdleS`, default 600 s (10 min), set via
`JOBD_LEASE_IDLE_S`; 0 disables the idle sweep (the `expires_at` TTL
sweep keeps running regardless - whichever deadline fires first wins).
Per-lease overrides are not in v1 (global option only). Leases with
evidence are touched at each sweep tick (only when the stamp changes,
no write churn).

`GET /v1/leases` (migration 007 era route) lists ALL states - including
terminal rows - so the SPA/CLI can manage externally-created leases;
`?state=` narrows to one state.

### event

Append-only audit log. Replaces the manual GPU-ownership log file.

| type | meaning |
|---|---|
| job_submitted, job_admitted, job_started, job_ended | lifecycle |
| job_reordered | manual move: actor, from, to |
| preempt_requested, lease_revoked | interruptible-hold handoff |
| probe_result | device inventory change, foreign process seen/cleared |
| store_decision | why a job did or did not schedule (feeds `why` queries) |

Fences are likewise listable: `GET /v1/fences` returns every row
(active + cleared/expired history, `state` column distinguishes them;
`?state=active|cleared` filters). `jobd fence list` / MCP `fence_list`
read the same route.

## Queue semantics

- One ordered queue per resource pool (per device, and per multi-device
  selector). FIFO by position; position can be moved manually.
- Backfill: a job behind a blocked head-of-line job may start early only if
  it (a) fits now and (b) has an estimate shorter than the blocker's
  remaining time, so it will finish before the blocker can start.
- Priorities set initial position; they never reorder a live queue.
- `not_before` gates start time but holds the position; a job that cannot
  start yet does not block backfill jobs that fit and finish in time.
- Static unsatisfiability (brief N): before fitting, each queued job is
  tested against the occupancy-free placement filter over the whole device
  registry (gpu kind, `requirements.runtime` vs device runtime,
  `requirements.model`/`requirements.arch` vs the device model and derived
  architecture (brief O — an arch no card in the registry could ever match
  names `arch=...` as the offender and flows around like a tag), every
  required tag present in a device/host label, `vram_each_mb` <= some card
  total, and the issue #6 idle-ceiling rule: a card with a FRESH probe
  showing no occupancy (no job, no foreign pid, no lease, no fence) has an
  authoritative idle-free ceiling, so `vram_each_mb` above the idle free of
  EVERY otherwise-matching card is also static (driver/firmware reservations
  keep idle free below total forever; incident: 12000MB demand on a 12288MB
  card idling at ~11898MB free starved the tier for hours). If no device could EVER match — the incident shape was
  `tags: ["cuda"]`, since tags are operator labels and probes never set
  them — the job refuses with the distinct stable reason `unsatisfiable`
  naming the offending dimension, and like a fenced head it registers NO
  backfill blocker: later jobs flow around it instead of starving behind a
  queue that can never move. A `host_pin` to a DOWN host is NOT
  unsatisfiable (the host can return) and keeps `no_fit`.
- Refusal audit: a `store_decision` refusal event is recorded only when a
  job's refusal REASON CHANGES, not once per scheduler tick (pre-brief-N
  per-tick writes bloated one blocked job to 14,145 events / 1.2MB job
  status payloads). The in-memory dedup map resets per broker process; a
  restart re-records at most one event per job.

## Selection model

A job declares requirements, not hosts: `gpus: 2, vram_each: 16GB,
model: v100`. The broker matches against probed device
inventory. `host_pin` restricts to one host when the caller insists.
**Target GPUs by capability, never by ordinal device position** (brief
O): device keys are probe-order and renumbered when hardware changes
(the socrates incident: the 3090 moved to `socrates:0`, the V100 to
`:1`, silently re-pointing every index pin). The supported dimensions:

- `requirements.runtime` restricts placement by GPU runtime: `""` (unset)
accepts any card; `cuda`, `rocm`, or `none` must match the device's
probe-reported runtime exactly, so a cuda job is never admitted onto a
rocm card (a fleet whose only VRAM-viable cards run another runtime
refuses with the stable why reason `runtime_mismatch`, device runtime
named in the detail; like foreign holds, a runtime mismatch never
becomes a backfill capacity blocker).
- `requirements.model` (brief O) is a case-insensitive substring against
the probe's device model string (`3090` matches
`NVIDIA GeForce RTX 3090`), expanded through a small documented alias
table (`v100` ⇄ `pg500` — the Tesla PG500-216 is a V100 board).
- `requirements.arch` (brief O) matches the device's derived compute
architecture exactly (`sm_86`, `sm_70`, `gfx1201`, `gfx1151`). ROCm
cards take the arch from the probe's `rocm-smi --showproductname`
GFX Version (written as the `arch:<x>` auto-tag); CUDA archs derive
from the model table. Fail-safe: a device whose architecture cannot be
derived never matches an arch requirement — the scheduler does not
guess.
A VRAM-viable card failing model/arch is skipped by every placement path
(`placeable`, `fit`, `staticMatch`, lease-preemption viability) and the
job refuses with the stable reason `capability_mismatch` naming the
candidate's actual model/arch vs the request; like `runtime_mismatch`
it is a hardware exclusion and NEVER becomes a backfill blocker. An
impossible model/arch for the WHOLE registry (no card could ever match
the label today) folds into the brief N static filter: `unsatisfiable`,
flow-around like a bad tag.

## ETA

`estimate(job)` returns: queue position, blockers with their remaining-time
estimates, projected start time. Estimates come from `est_duration_s` or,
once history exists, the median of completed durations sharing the job's
`signature`.

## Constraints (v1 keep, v2+ extend)

- Exclusivity group: a device may declare `max_concurrent: 1` (the
  single-process-per-device exclusivity rule).
- Fences: a device or host may be fenced (unavailable for new admission)
  without being retired - the "GPU0 off-limits until OUT" pattern.
- v2+ candidates: affinity/anti-affinity, gang multi-host holds.
