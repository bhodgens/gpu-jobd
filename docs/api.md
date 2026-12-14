# API surface

One broker, three front-ends sharing the same verbs: HTTP (the transport of
record), CLI (humans and shell), MCP (agents). CLI and MCP are thin clients
over the HTTP API.

## Verbs

### submit
Create a job.

    POST /v1/jobs
    {
      "idempotency_key": "bench-gptq-nightly-2026-12-10",
      "queue": "gpu",
      "requirements": {"gpus": 1, "vram_each_mb": 16000, "tags": ["v100-or-better"],
                       "allow_foreign": false},
      "host_pin": null,
      "command": ["bash", "-lc", "~/bench/run.sh"],
      "est_duration_s": 2700,
      "deadline_s": 7200,
      "stall_after_s": 900,
      "not_before": null,
      "depends_on": null,
      "may_preempt_tags": [],
      "priority": "normal",
      "submitter": "hermes-session-sa-1",
      "notify_url": null,
      "cleanup_orphans": false,
      "foreign_policy": "block",
      "fit_margin_mb": 2048
    }

Duplicate `idempotency_key` returns the original job, HTTP 200 with
`duplicate: true`.

`foreign_policy` (optional, migration 007, default `block`) replaces the
legacy `requirements.allow_foreign` boolean with a three-way policy for
devices a probe saw occupied by foreign compute processes:

| policy | semantics |
|---|---|
| `block` (default) | any fresh foreign occupancy refuses the card (`why: foreign_work`; stale verdicts refuse fail-safe as `probe_stale`) |
| `fit` | the card may host the job DESPITE foreign occupancy if the probe is fresh AND live `vram_free_mb - fit_margin_mb >= vram_each_mb`; insufficient headroom refuses with the new reason `foreign_fit`, stale/unknown probe data still refuses as `probe_stale` (fail-safe unchanged). `max_concurrent` and leases STILL bind under fit — the gpu-box-2 one-HIP-process rule survives via `max_concurrent` |
| `ignore` | foreign check skipped entirely (= old `allow_foreign: true`) |

Legacy mapping: `requirements.allow_foreign=true` maps to `ignore` when
`foreign_policy` is absent; an explicit `foreign_policy` wins when both are
provided. `allow_foreign` stays accepted for API compat and is reflected in
the job view alongside `foreign_policy` + `fit_margin_mb`. `fit_margin_mb`
(int MB, default 2048) only matters under `fit`; it may also be posted
inside `requirements` (top-level wins). CLI: `--foreign-policy
block|fit|ignore`, `--fit-margin 2g|2048m` (same parsing as `--vram`).
Estimate/backfill treat fit-admitted jobs normally — foreign occupancy is
already netted out of `vram_free_mb` by the probe.

`notify_url` (optional): on a terminal transition the broker POSTs a signed
notification to this URL (see "Terminal notification" in
docs/data-model.md). CLI: `--notify <url>`. Opt-in per job; unset means no
back-channel for that job.

`cleanup_orphans` (optional, default false): when the job ends, the broker
TERMs (then KILLs after the grace window) the job's process group, so
daemonized children or stray launches do not linger on the devices as
`foreign_work`. CLI: `--cleanup-orphans`. Trade-off: cleanup is per-job -
orphans left by jobs *without* the flag still show up as `foreign_work`
and block admission on that card. Legacy note: jobs submitted before this
field existed opted in by putting `"cleanup-orphans"` in
`may_preempt_tags`; that tag convention is still honored for those rows
but is deprecated for new submits. See the leases section.

Note: a job blocked by a card whose probe data is stale (older than the
staleness threshold, or marked `stale` after a failed probe) gets reason
`probe_stale`, with the age of the last successful probe in the detail —
stale occupancy data refuses fail-safe rather than silently inheriting a
`foreign_work` block forever.

CLI: `jobd submit --gpus 1 --vram 16g --est 45m --deadline 2h --stall-after 15m --allow-foreign --foreign-policy fit --fit-margin 2g --notify https://... --cleanup-orphans -- bash -lc '...'`
MCP: `job_submit` (args `cleanup_orphans: true`, `foreign_policy`, `fit_margin_mb`)

### status / list
    GET /v1/jobs/{id}         # full record incl. events
    GET /v1/jobs?state=queued&queue=gpu
CLI: `jobd status <id>`, `jobd list [--queue gpu] [--state queued]`
MCP: `job_status`, `job_list`

### wait (MCP only)
`job_wait {id, timeout_s (default 600, max 3600), poll_s (default 3)}` is
client-side long-poll over `GET /v1/jobs/{id}` - there is no server route.
The MCP front-end polls every `poll_s` until the job reaches a terminal
state (`done|failed|canceled|preempted|timed_out`), then returns
`{id, state, exit_code}`. If `timeout_s` elapses first it returns the last
observed non-terminal state with `timed_out_wait: true` - a normal result,
not an error. Lets an agent block on completion instead of burning turns
polling `job_status`.

### estimate
Queue position, blockers, projected start.

    GET /v1/jobs/{id}/estimate
    {"position": 2, "queue_depth": 3, "blockers": [{"job": 7, "est_remaining_s": 1800}],
     "projected_start": 1733769900}

(projected_start: unix seconds UTC; null when no estimate is computable)

CLI: `jobd estimate <id>`
MCP: `job_estimate`

### cancel
    POST /v1/jobs/{id}/cancel     # queued: removed; running: TERM then KILL after grace
CLI: `jobd cancel <id>`
MCP: `job_cancel`

### beat
Heartbeat a running job (resets its `stall_after_s` watchdog clock).

    POST /v1/jobs/{id}/beat   {"actor": "..."}
    {"ok": true}

CLI: `jobd beat <id>`
MCP: `job_beat`

### move (manual reorder)
    POST /v1/jobs/{id}/move   {"position": 1}
Event-logged with actor. Manual moves always win; priorities never reorder.
CLI: `jobd move <id> 1`
MCP: `job_move`

### logs
    GET /v1/jobs/{id}/logs?offset=0
Streams the on-target log via the transport.
CLI: `jobd logs <id> [--follow]`
MCP: `job_logs`

### hosts / devices
    GET /v1/hosts            # state, last probe
    POST /v1/hosts           # register: {name, ssh_target, ssh_port, tags, actor}
                             # upserts + probes immediately; 502 on probe failure
    GET /v1/devices          # inventory incl. foreign_pid_summary + foreign_occupied
                             # + last_probe_at (unix s UTC, null if never probed)
                             # + probe_stale (bool: true when the device state is
                             #   'stale' - the host's last probe failed, so
                             #   occupancy/VRAM data is suspect - or a foreign
                             #   mark exists with no probe timestamp to age it
                             #   against)
    POST /v1/devices/{ext_id}/config   # {max_concurrent, tags, actor}
CLI: `jobd hosts`, `jobd hosts add <name> <ssh_target>`, `jobd devices`,
     `jobd device config <ext_id> --max-concurrent N --tags a,b`
     (`jobd devices` shows an AGE column: time since the last successful probe)
MCP: `hosts`, `devices`, `device_config`

### why (schedulability)
Why a job has not started.

    GET /v1/jobs/{id}/why
    {"reason": "foreign_work", "detail": "needs 1 gpu(s) with 16000MB free each: only candidate gpu-box-1:gpu0 (16800MB free) is occupied by foreign compute work (foreign pids: pid 31337 vllm 33000MB)"}

Stable reasons: `no_fit`, `fenced`, `not_before`, `depends_on`,
`blocked_by_lease`, `foreign_work`, `probe_stale`, `foreign_fit`.
`foreign_fit` (migration 007) is a policy=`fit` refusal: the live free
minus the job's margin was insufficient, e.g.
`needs 1 gpu(s) with 26000MB free each: candidate h1:gpu0: needs 26000MB + margin 4096MB, live free 30000MB (foreign pids: pid 777 vllm 2000MB)`.
Like `foreign_work`/`probe_stale`, a `foreign_fit` refusal never becomes a
backfill capacity blocker.

CLI: `jobd why <id>`
MCP: `job_why_not_scheduled`

### leases (standalone holds)
    POST /v1/leases          {"holder": "...", "device_ids": [...], "tags": ["interruptible"]}
    GET  /v1/leases[?state=held]   # ALL states by default (held/released/
                             # revoked/expired — incl. terminal history; the
                             # UI filters client-side). Row keys: id, holder,
                             # device_ids, tags, acquired_at, released_at,
                             # expires_at, state
    POST /v1/leases/{id}/release
    POST /v1/leases/{id}/renew
Used by supervisors that hold a slot outside a job (e.g. an inference server).

Orphan cleanup: a job submitted with `cleanup_orphans: true` (API/CLI
`--cleanup-orphans`/MCP) opts its processes into broker-side cleanup - when
the job ends, the broker signals (TERM, then KILL after the grace window)
its process group, so children or stray launches do not linger as
`foreign_work`. The opt-in is per-job: cleanup only covers orphans
attributable to jobs that asked for it. Orphans from jobs *without* it
remain visible as `foreign_work` and keep refusing new admission on that
card - operator-protected long-runners stay untouched, but a plain job's
strays must be cleaned up manually. Legacy: the pre-migration-006
convention of putting `"cleanup-orphans"` in `may_preempt_tags` is still
accepted on submit and honored for old rows, but is deprecated.
CLI: `jobd lease acquire|release|renew|list [--state held]`
MCP: `lease_acquire`, `lease_release`, `lease_renew`, `lease_list`

### fences
    POST /v1/fences          {"device_ids": [...], "reason": "ws73 chain owns GPU0", "until": "..."}
    GET  /v1/fences[?state=active]  # ALL rows by default (active + cleared
                             # history). Row keys: id, device_ids, reason,
                             # actor, created_at, until, cleared_at, state
Blocked admission; logged. Cleared by POST /v1/fences/{id}/clear or expiry.
CLI: `jobd fence <device> [--until ...]`, `jobd fence list [--state active]`
MCP: `fence_set`, `fence_clear`, `fence_list`

## MCP tool list (v1)

job_submit, job_status, job_list, job_wait, job_estimate, job_cancel,
job_move, job_logs, job_why_not_scheduled, job_beat, hosts, devices,
device_config, lease_acquire, lease_release, lease_renew, lease_list,
fence_set, fence_clear, fence_list, events
(21 tools). Submit arguments include deadline_s, stall_after_s, notify_url,
cleanup_orphans, foreign_policy, fit_margin_mb, and legacy
requirements.allow_foreign; job_wait blocks client-side until the job
turns terminal or its timeout_s elapses (see the wait verb above);
lease_acquire includes expires_in_s; lease_list/fence_list take an optional
state filter; device_config sets max_concurrent and tags.

## Conventions

- All responses `--json`-able; CLI defaults to human tables.
- Every mutating call takes an optional `actor` (agent session id) and it is
  recorded in the event log.
- Times: UTC in JSON; CLI renders local.
