# jobd CLI verb + flag inventory

Captured from `jobd submit --help` etc. against the fleet build on
2026-12-16, broker 10.9.8.72:7677. Re-check `--help` per verb after
redeploys — capability flags (`--model`, `--arch`) are expected to land via
migration; as of authoring they do NOT exist yet, target with
`--runtime` + `--tags` + `--host-pin` instead.

Global: `JOBD_URL` env selects the broker for all client verbs. Every verb
accepts `--json` (raw JSON instead of human table). Mutating verbs accept
`--actor <identity>` (recorded in the event log).

## submit

Requirement flags (all nest into `requirements`):
| flag | meaning |
|---|---|
| `--gpus N` | GPU count required |
| `--vram 16g\|16000m` | VRAM **per GPU** (same size parsing everywhere) |
| `--mem MB` | host memory MB |
| `--cpus N` | CPU cores |
| `--tags a,b` | requirement tags — matched against **operator device/host labels**, not capabilities |
| `--host-pin NAME` | pin to one host name (socrates/borg/gala) |
| `--runtime cuda\|rocm\|none` | exact GPU-runtime match required; empty = any; unknown value = 400 |
| `--cpu-only` | deliberate zero-requirement bypass for non-cpu queues (validation-only, not stored) |

Scheduling / lifecycle:
| flag | meaning |
|---|---|
| `--queue NAME` | default `default`; fleet uses `gpu`, `cpu`, `linux` |
| `--est 45m\|2700s\|2h` | estimated duration (drives ETA/backfill) |
| `--deadline 2h` | hard cap; watchdog TERM/KILL past it → state `timed_out` |
| `--stall-after 15m` | no beat within window → TERM/KILL |
| `--not-before 03:00\|RFC3339\|unix` | start gate |
| `--after JOBID` | run after that job completes (dependency) |
| `--priority NAME` | default `normal`; only sets initial position — manual `move` always wins |
| `--may-preempt tags` | comma-separated preemptable lease tags (e.g. `interruptible`) |
| `--idempotency-key K` | duplicate key returns the original job (`duplicate: true`) |
| `--submitter ID` | identity recorded on the job |

Occupancy / hygiene:
| flag | meaning |
|---|---|
| `--foreign-policy fit\|block\|ignore` | default `fit` (see SKILL.md §4) |
| `--fit-margin 2g\|2048m` | fit-mode safety margin, default 2048 MB |
| `--allow-foreign` | legacy → `ignore` |
| `--no-cleanup-orphans` | disable the **default** post-exit process-group TERM/KILL |
| `--cleanup-orphans` | legacy no-op (default already on) |
| `--notify URL\|none` | terminal-state webhook; unset inherits broker `JOBD_NOTIFY_URL`; `none` opts out |
| `--lint-override` | accept despite CRITICAL model-size lint (validation-only) |

Command goes after `--`: `jobd submit <flags> -- bash -lc './run.sh'`.
argv elements are POSIX-quoted by the scheduler, so multi-word scripts
arrive intact.

## status / list / estimate / cancel / beat / move / logs / why

| verb | usage |
|---|---|
| `status <id>` | full record incl. events |
| `list [--queue Q] [--state S]` | `queued\|running\|...` filters |
| `estimate <id>` | position, queue_depth, blockers (with est_remaining_s), projected_start |
| `cancel <id>` | queued: removed; running: TERM then KILL after grace |
| `beat <id>` | reset stall watchdog |
| `move <id> <position>` | manual reorder (1-based) |
| `logs <id> [--follow] [--offset N]` | streamed from target host |
| `why <id>` | schedulability (references/why-reasons.md) |

## hosts / devices / device

| verb | usage |
|---|---|
| `hosts` | state + last probe per host |
| `hosts add <name> <ssh_target> [--tags a,b]` | register + immediate probe (502 on probe failure) |
| `devices` | inventory: model, runtime, vram total/free, tags, max_concurrent, fenced, foreign_occupied, state, AGE since last good probe (`--json` adds probe_stale, foreign_pids, last_probe_at) |
| `device config <ext_id> [--max-concurrent N] [--tags a,b]` | operator config — changing tags changes what future `--tags` matches |

## lease

| verb | usage |
|---|---|
| `lease acquire --holder H --devices <keys,csv> [--expires-in 2h] [--tag a,b]` | ALWAYS pass `--expires-in` |
| `lease renew <id>` | keepalive stamp against the 10-min idle sweep |
| `lease release <id>` | explicit release |
| `lease list [--state held]` | default shows ALL states incl. history |

Idle rule: held lease + no renew + no running broker job on its devices +
no probe-visible usage for `JOBD_LEASE_IDLE_S` (600; 0 disables) → `expired`.
Device usage = VRAM draw-down >256 MB or host load1 > `JOBD_LEASE_IDLE_LOAD1` (1.0).

## fence

| verb | usage |
|---|---|
| `fence <device[,devices]> [--reason R] [--until 18:00\|RFC3339\|unix]` | admin hold (alias of fence set) |
| `fence list [--state active]` | default ALL states incl. cleared history |
| `fence clear <id>` | lift |

## serve / mcp

`jobd serve --addr 0.0.0.0:7677 --db ~/.gpu-jobd/state.db` runs the broker
(systemd user unit `jobd` on socrates — restart ONLY via
`systemctl --user`). `jobd mcp` is the stdio MCP server agents connect to
(21 tools; env `JOBD_URL`).

## HTTP (/v1, snake_case JSON)

POST/GET `/v1/jobs`, GET `/v1/jobs/{id}` (+`/estimate` `/why` `/logs`
`/events` via entity params), POST `/v1/jobs/{id}/cancel|move|beat`,
GET/POST `/v1/hosts`, GET `/v1/devices`,
POST `/v1/devices/{ext_id}/config`, POST `/v1/leases` (+
`/v1/leases/{id}/release|renew`), GET `/v1/leases`, POST/GET `/v1/fences`
(+ `/v1/fences/{id}/clear`), GET `/v1/events?entity_type=job&entity_id=N`.
Raw `/v1/*` is unauthenticated (LAN trust); web UI is behind basic auth
(`JOBD_WEB_USER`/`JOBD_WEB_PASS`, default admin/admin — change before any
exposure beyond LAN).
