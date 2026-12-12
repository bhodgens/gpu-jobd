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
      "submitter": "hermes-session-sa-1"
    }

Duplicate `idempotency_key` returns the original job, HTTP 200 with
`duplicate: true`.

Note: a job blocked by a card whose probe data is stale (older than the
staleness threshold, or marked `stale` after a failed probe) gets reason
`probe_stale`, with the age of the last successful probe in the detail —
stale occupancy data refuses fail-safe rather than silently inheriting a
`foreign_work` block forever.

CLI: `jobd submit --gpus 1 --vram 16g --est 45m --deadline 2h --stall-after 15m --allow-foreign -- bash -lc '...'`
MCP: `job_submit`

### status / list
    GET /v1/jobs/{id}         # full record incl. events
    GET /v1/jobs?state=queued&queue=gpu
CLI: `jobd status <id>`, `jobd list [--queue gpu] [--state queued]`
MCP: `job_status`, `job_list`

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
`blocked_by_lease`, `foreign_work`, `probe_stale`.

CLI: `jobd why <id>`
MCP: `job_why_not_scheduled`

### leases (standalone holds)
    POST /v1/leases          {"holder": "...", "device_ids": [...], "tags": ["interruptible"]}
    POST /v1/leases/{id}/release
    POST /v1/leases/{id}/renew
Used by supervisors that hold a slot outside a job (e.g. an inference server).
CLI: `jobd lease acquire|release|renew`
MCP: `lease_acquire`, `lease_release`, `lease_renew`

### fences
    POST /v1/fences          {"device_ids": [...], "reason": "ws73 chain owns GPU0", "until": "..."}
Blocked admission; logged. Cleared by POST /v1/fences/{id}/clear or expiry.
CLI: `jobd fence <device> [--until ...]`
MCP: `fence_set`, `fence_clear`

## MCP tool list (v1)

job_submit, job_status, job_list, job_estimate, job_cancel, job_move,
job_logs, job_why_not_scheduled, job_beat, hosts, devices, device_config,
lease_acquire, lease_release, lease_renew, fence_set, fence_clear, events
(18 tools). Submit arguments include deadline_s, stall_after_s, and
requirements.allow_foreign; lease_acquire includes expires_in_s;
device_config sets max_concurrent and tags.

## Conventions

- All responses `--json`-able; CLI defaults to human tables.
- Every mutating call takes an optional `actor` (agent session id) and it is
  recorded in the event log.
- Times: UTC in JSON; CLI renders local.
