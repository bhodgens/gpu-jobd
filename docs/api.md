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
                       "runtime": "cuda", "model": "v100", "arch": "sm_70",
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
      "cleanup_orphans": true,
      "foreign_policy": "fit",
      "fit_margin_mb": 2048,
      "cpu_only": false
    }

Duplicate `idempotency_key` returns the original job, HTTP 200 with
`duplicate: true`.

#### Submit defaults (since 2026-12-14)

| field | default | opt-out |
|---|---|---|
| `foreign_policy` | `fit` when unset | `--foreign-policy block` / explicit `"block"` (full fail-safe refusal) or `"ignore"` |
| `cleanup_orphans` | `true` when absent | `"cleanup_orphans": false` in the body / `jobd submit --no-cleanup-orphans` |
| `notify_url` | broker's `JOBD_NOTIFY_URL` env (fleet default, read once at serve start) | `--notify none` (case-insensitive sentinel) / `"notify_url": "none"` opts that job out; precedence explicit URL > `none` > env default |
| `fit_margin_mb` | 2048 | explicit value |

`foreign_policy` (optional, migration 007, default `fit`) replaces the
legacy `requirements.allow_foreign` boolean with a three-way policy for
devices a probe saw occupied by foreign compute processes:

| policy | semantics |
|---|---|
| `fit` (default) | the card may host the job DESPITE foreign occupancy if the probe is fresh AND live `vram_free_mb - fit_margin_mb >= vram_each_mb`; insufficient headroom refuses with the new reason `foreign_fit`, stale/unknown probe data still refuses as `probe_stale` (fail-safe unchanged). `max_concurrent` and leases STILL bind under fit — the gpu-box-2 one-HIP-process rule survives via `max_concurrent` |
| `block` (explicit opt-out) | any fresh foreign occupancy refuses the card (`why: foreign_work`; stale verdicts refuse fail-safe as `probe_stale`) |
| `ignore` | foreign check skipped entirely (= old `allow_foreign: true`) |

Legacy mapping: `requirements.allow_foreign=true` maps to `ignore` when
`foreign_policy` is absent; an explicit `foreign_policy` wins when both are
provided (the mapping takes precedence over the `fit` default). The SQLite
column default stays `block` — rows rebuilt from pre-007 migrations keep
their old semantics; only NEW creates resolve empty -> `fit`. `allow_foreign`
stays accepted for API compat and is reflected in
the job view alongside `foreign_policy` + `fit_margin_mb`. `fit_margin_mb`
(int MB, default 2048) only matters under `fit`; it may also be posted
inside `requirements` (top-level wins). CLI: `--foreign-policy
block|fit|ignore`, `--fit-margin 2g|2048m` (same parsing as `--vram`).
Estimate/backfill treat fit-admitted jobs normally — foreign occupancy is
already netted out of `vram_free_mb` by the probe.

`notify_url` (optional): on a terminal transition the broker POSTs a signed
notification to this URL (see "Terminal notification" in
docs/data-model.md). Fleet default: `JOBD_NOTIFY_URL` (http/https) set on
the broker process — jobs that omit `notify_url` inherit it and land
`notify_state: pending`. `--notify none` (or `"notify_url": "none"`,
case-insensitive) is the explicit per-job opt-out (`notify_state: none`).
Precedence: explicit URL > `none` > env default. CLI: `--notify <url>`.

`cleanup_orphans` (optional, default true): when the job ends, the broker
TERMs (then KILLs after the grace window) the job's process group, so
daemonized children or stray launches do not linger on the devices as
`foreign_work`. Absent from the body -> true; explicit `false` (or CLI
`--no-cleanup-orphans`) disables it per job. `--cleanup-orphans` still
works (redundant explicit true). Trade-off: cleanup is per-job -
orphans left by jobs that opted *out* still show up as `foreign_work`
and block admission on that card. Legacy note: jobs submitted before this
field existed opted in by putting `"cleanup-orphans"` in
`may_preempt_tags`; that tag convention is still honored for those rows
but is deprecated for new submits. See the leases section.

##### Requirements normalization and the zero-req rule (since 2026-12-14)

The submit decoder is shape-strict (incident job 214: flat args silently
decoded to zero requirements and admitted unleased):

- **Flat keys are lifted.** Requirement keys sent at the top level
  (`gpus`, `vram_each_mb`, `mem_mb`, `cpus`, `tags`, `host_pin`,
  `runtime`, `model`, `arch`, `allow_foreign`) with **no** `requirements` object are lifted into one
  and the submit is accepted — but the job records a
  `store_decision {action: "normalized", reason: "flat_requirements"}`
  event so the broker log always shows the lift. A flat key *alongside* a
  `requirements` object is ambiguous and rejected 400 (nest it); an
  explicitly wrong-typed value (e.g. `"gpus": "one"`, nested or flat) is
  a 400, never a silent zero.
- **All-zero requirements on a non-cpu queue are rejected 400:**
  `requirements are all zero; state what you need (gpus/vram/mem/cpus/runtime/model/arch) or
  submit to the cpu queue`. Zero in every dimension means `gpus == 0 &&
  vram_each_mb == 0 && mem_mb == 0 && cpus == 0` with empty `tags`,
  empty `host_pin`, empty `runtime`, empty `model` and empty `arch` (`allow_foreign` is not a dimension). The `cpu` queue
  with zero requirements stays legal.
- **`requirements.runtime`** (brief M) is an optional GPU-runtime placement
  constraint: `""` (default) accepts any card; `cuda`, `rocm`, or `none`
  must exactly match the device's probe-reported runtime. An unknown value
  is a 400 (`requirements.runtime must be one of cuda|rocm|none (empty = any)`).
  The scheduler refuses to place a runtime-constrained job on cards that
  cannot run it (`why: runtime_mismatch`), and such a refusal never blocks
  backfill of jobs the fleet can actually run.
- **`requirements.model` / `requirements.arch`** (brief O) target GPUs by
  CAPABILITY — this is the supported way to point a job at specific
  hardware; ordinal device keys (`h1:0`, `h1:1`) are probe-order and are
  **deprecated as targeting** because they renumber when hardware or probe
  order changes (see the stability warning under devices below).
  - `model`: case-insensitive substring against the probe's device model
    string (`"3090"` matches `NVIDIA GeForce RTX 3090`), with a tiny
    documented alias table for vendor-name drift (`v100` ⇄ `pg500`: the
    Tesla PG500-216 IS a V100 board). Empty = any.
  - `arch`: exact case-insensitive match against the device's derived
    compute architecture — `sm_86` (3090/3060), `sm_70` (V100/PG500),
    `gfx1201` (R9700), `gfx1151` (Strix 8060S). ROCm cards prefer the
    authoritative probe value (rocm-smi `--showproductname` GFX Version);
    CUDA archs derive from the model table. A device whose architecture
    cannot be derived NEVER matches an arch requirement (fail-safe — the
    scheduler does not guess). Empty = any.
  Both are trimmed at submit. Placement refusals report
  `why: capability_mismatch` (names the candidate, its model/arch, and the
  requested value) and never block backfill; when NO card in the registry
  could ever satisfy the model/arch (an impossible label today), the
  static filter reports `unsatisfiable` and the head flows around like a
  bad tag.
- **`cpu_only` (body field, default false)** is the deliberate bypass:
  it permits an all-zero submit on a non-cpu queue. It is validation-only
  — never stored, never echoed in the job view. CLI: `--cpu-only`.
  MCP: `job_submit {cpu_only: true}` (the tool description teaches the
  rule; the schema stays permissive since CLI/HTTP share the endpoint).
  The CLI pre-checks the same rule client-side (exit 1, same sentence).
- **Pre-flight model-size lint:** every GPU submit (`gpus > 0` or
  `vram_each_mb > 0`) runs a cheap, local-filesystem-only scan of the
  command string for model paths (`-m`, `--model*`, `--lora*` flags,
  including paths quoted inside `bash -c` strings; `.gguf`/
  `.safetensors`/`.pt` or path-looking values; llama.cpp multi-shard
  `-00001-of-000NN` groups are summed across sibling shards). Summed
  size in MiB > declared `vram_each_mb` => **400 rejection** quoting the
  finding (`model X (NMB) does not fit declared vram requirement (MB) -
  admission will pass but the load will OOM; raise --vram to >= N+2048MB`).
  A path the broker cannot see (e.g. a borg-pinned model) is a WARN only —
  the job is still created and the findings ride on it as a
  `store_decision {action: 'lint', findings: [...]}` event; the lint never
  false-blocks and never touches ssh/network.
- **Pre-flight usable-idle-free gate (issue #7):** a GPU submit whose
  `vram_each_mb` exceeds the best usable idle free across its candidate
  cards (capability + tag match, host_pin respected) is rejected with a
  **400** quoting the ceiling. A card's usable ceiling = its fresh probe's
  idle free PLUS the declared VRAM of jobs currently placed on it (released
  by the time this job admits — dual tenancy stays legal), clamped to the
  card total. For `gpus: N` the binding ceiling is the Nth-largest per-card
  value. The gate ABSTAINS (never rejects) when information is incomplete:
  a candidate card with a foreign occupancy verdict, a stale/never-probed
  card, a missing pool, or a non-GPU demand all pass through to the
  scheduler (which classifies the hard case as `unsatisfiable` per the
  issue #6 idle-ceiling rule).
- **`lint_override` (body field, default false)** is the deliberate
  bypass of a CRITICAL lint finding: validation-only — never stored,
  never echoed in the job view (the lint event is still recorded).
  CLI: `--lint-override`. MCP: `job_submit {lint_override: true}`.

Note: a job blocked by a card whose probe data is stale (older than the
staleness threshold, or marked `stale` after a failed probe) gets reason
`probe_stale`, with the age of the last successful probe in the detail —
stale occupancy data refuses fail-safe rather than silently inheriting a
`foreign_work` block forever.

CLI: `jobd submit --gpus 1 --vram 16g --runtime cuda --model v100 --arch sm_70 --est 45m --deadline 2h --stall-after 15m --allow-foreign --foreign-policy block --fit-margin 2g --notify https://... --no-cleanup-orphans -- bash -lc '...'` (or `--cpu-only` to deliberately submit an unconstrained job to a non-cpu queue, `--lint-override` to accept a CRITICAL submit lint)
MCP: `job_submit` (args `cleanup_orphans` (default true), `foreign_policy` (default fit), `fit_margin_mb`, `notify_url` (fleet default + `none`), `cpu_only` (zero-req bypass, validation-only), `lint_override` (submit-lint bypass, validation-only))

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
     (`jobd devices` shows an AGE column: time since the last successful probe,
     and a CAP column: the arch/runtime capability auto-tags)
MCP: `hosts`, `devices`, `device_config`

> **Device keys are probe-order, not stable (brief O).** The `ext_id`
> (`host:key`, e.g. `socrates:0`) remains the device IDENTITY for leases,
> fences, and job `device_ids`, but the ordinal key renumbers when
> hardware changes or the probe lists cards in a new order — after the
> socrates hardware change the 3090 became `socrates:0` and the V100
> moved to `:1`, silently re-pointing anything that pinned by index.
> Target NEW work by capability instead: `requirements.model` /
> `requirements.arch` (CLI `--model` / `--arch`), or `host_pin` (host
> names ARE stable). Leases still acquire by `device_ids`: take the ids
> from a FRESH `jobd devices` read immediately before acquiring, and
> re-check them after any hardware change.

### why (schedulability)
Why a job has not started.

    GET /v1/jobs/{id}/why
    {"reason": "foreign_work", "detail": "needs 1 gpu(s) with 16000MB free each: only candidate gpu-box-1:gpu0 (16800MB free) is occupied by foreign compute work (foreign pids: pid 31337 vllm 33000MB)"}

Stable reasons: `no_fit`, `fenced`, `not_before`, `depends_on`,
`blocked_by_lease`, `foreign_work`, `probe_stale`, `foreign_fit`,
`runtime_mismatch`, `capability_mismatch`, `unsatisfiable`.
`foreign_fit` (migration 007) is a policy=`fit` refusal: the live free
minus the job's margin was insufficient, e.g.
`needs 1 gpu(s) with 26000MB free each: candidate h1:gpu0: needs 26000MB + margin 4096MB, live free 30000MB (foreign pids: pid 777 vllm 2000MB)`.
`runtime_mismatch` (brief M) means every VRAM-viable card runs a GPU
runtime excluded by `requirements.runtime`, e.g.
`needs 1 gpu(s): candidate h1:gpu0 runs runtime "cuda", job requires requirements.runtime "rocm"`
— a permanent hardware exclusion, not contention.
`capability_mismatch` (brief O) means every VRAM-viable card fails the
job's `requirements.model` / `requirements.arch` capability filter, e.g.
`needs 1 gpu(s): candidate h1:gpu0: device arch sm_86 (model "NVIDIA GeForce RTX 3090"), job requires requirements.arch "sm_70"`
— the same permanent-hardware-exclusion class as `runtime_mismatch`,
never a backfill blocker.
`unsatisfiable` (brief N) means the job's requirements can never match ANY
device in the fleet under the occupancy-free static filter (device kind,
runtime, model substring, derived arch, tag labels, vram_each vs card TOTAL,
and the issue #6 idle-ceiling rule: vram_each above the observed IDLE free of
every otherwise-matching card — an idle card's free reading is its permanent
ceiling, driver reservations keep idle free below total, e.g. a 12288MB card
idling at 11898MB) — the incident shape was
`requirements.tags: ["cuda"]` when no device/host label contains it, e.g.
`needs 1 gpu(s) with 10000MB each: no device in the fleet can ever match (static filter): tags="cuda" unmatched (known device tags: [none]; known host tags: [none]; runtimes: [cuda])`.
Like `foreign_work`/`probe_stale`, neither a `foreign_fit` nor a
`runtime_mismatch` nor a `capability_mismatch` nor an `unsatisfiable` refusal ever becomes a backfill
capacity blocker: later jobs flow around such heads instead of starving.
Event churn (brief N): refusal `store_decision` events are recorded only
when a job's refusal REASON CHANGES, not once per scheduler tick (the
pre-fix per-tick writes produced 14,145 identical rows on one blocked job
in 12.5h and a 1.2MB job_status payload). The `why` maps still refresh
every tick, so `GET /v1/jobs/{id}/why` stays current.

CLI: `jobd why <id>`
MCP: `job_why_not_scheduled`

### leases (standalone holds)
    POST /v1/leases          {"holder": "...", "device_ids": [...], "tags": ["interruptible"]}
    GET  /v1/leases[?state=held]   # ALL states by default (held/released/
                             # revoked/expired — incl. terminal history; the
                             # UI filters client-side). Row keys: id, holder,
                             # device_ids, tags, acquired_at, released_at,
                             # expires_at, last_activity_at, state
    POST /v1/leases/{id}/release
    POST /v1/leases/{id}/renew  # keepalive: stamps last_activity_at so the
                             # idle sweep does not expire the hold
Idle-lease enforcement: a held lease with no renew, no running job on its
devices, and no probe-visible device usage for JOBD_LEASE_IDLE_S seconds
(default 600 = 10 min; 0 disables) auto-expires to `expired`. See
docs/data-model.md "lease" for the full evidence rules.
Used by supervisors that hold a slot outside a job (e.g. an inference server).

Orphan cleanup: jobs run with `cleanup_orphans` ON by default (since
2026-12-14; absent in the body -> true) - when the job ends, the broker
signals (TERM, then KILL after the grace window) its process group, so
children or stray launches do not linger as `foreign_work`. Per-job
opt-OUT: `"cleanup_orphans": false` (API/MCP) or
`jobd submit --no-cleanup-orphans` (CLI) disables it - orphan cleanup then
only covers jobs that did not opt out. Orphans from opted-out jobs
remain visible as `foreign_work` and keep refusing new admission on that
card - operator-protected long-runners stay untouched, but an opted-out
job's strays must be cleaned up manually. Legacy: the pre-migration-006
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
cleanup_orphans, foreign_policy, fit_margin_mb, model, arch (brief O
capability targeting), and legacy
requirements.allow_foreign; job_wait blocks client-side until the job
turns terminal or its timeout_s elapses (see the wait verb above);
lease_acquire includes expires_in_s; lease_list/fence_list take an optional
state filter; device_config sets max_concurrent and tags.

## Conventions

- All responses `--json`-able; CLI defaults to human tables.
- Every mutating call takes an optional `actor` (agent session id) and it is
  recorded on the emitted events (issue #8: when the
  request carries `X-Jobd-Transport` — set by the MCP client as `mcp`, by
  the CLI as `cli` — or arrives through the web SPA proxy (login identity
  stamped `X-Jobd-Web-User`), the event actor becomes
  `<actor>:<transport>`; `X-Jobd-Default-Actor` (env `JOBD_ACTOR`) supplies
  the name when the body carries none. Unmarked raw HTTP keeps the bare
  actor verbatim. This makes parallel sessions sharing one broker distinguishable
  in the audit log — label channel truthfully; the name is not provable
  on the public /v1 surface).
- Times: UTC in JSON; CLI renders local.
