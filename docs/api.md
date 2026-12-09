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
      "requirements": {"gpus": 1, "vram_each_mb": 16000, "tags": ["v100-or-better"]},
      "host_pin": null,
      "command": ["bash", "-lc", "~/bench/run.sh"],
      "est_duration_s": 2700,
      "not_before": null,
      "depends_on": null,
      "may_preempt_tags": [],
      "priority": "normal",
      "submitter": "hermes-session-sa-1"
    }

Duplicate `idempotency_key` returns the original job, HTTP 200 with
`duplicate: true`.

CLI: `jobd submit --gpus 1 --vram 16g --est 45m --tags v100-or-better -- bash -lc '...'`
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
     "projected_start": "2026-12-10T05:15:00Z"}

CLI: `jobd estimate <id>`
MCP: `job_estimate`

### cancel
    POST /v1/jobs/{id}/cancel     # queued: removed; running: TERM then KILL after grace
CLI: `jobd cancel <id>`
MCP: `job_cancel`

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
    GET /v1/devices          # inventory incl. foreign_pid_summary
CLI: `jobd hosts`, `jobd devices`
MCP: `hosts`, `devices`

### why (schedulability)
Why a job has not started.

    GET /v1/jobs/{id}/why
    {"reason": "no_fit", "detail": "needs 16000MB free on one gpu; only candidate gpu-box-2:gpu0 has 3400MB (foreign pid 31337 holds 33GB)"}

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
job_logs, job_why_not_scheduled, hosts, devices, lease_acquire,
lease_release, lease_renew, fence_set, fence_clear, events

## Conventions

- All responses `--json`-able; CLI defaults to human tables.
- Every mutating call takes an optional `actor` (agent session id) and it is
  recorded in the event log.
- Times: UTC in JSON; CLI renders local.
