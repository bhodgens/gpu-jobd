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

## Architecture

One binary, two roles:

- `jobd serve` - the broker. Holds all state in SQLite (WAL mode), runs
  the scheduling loop, and drives remote hosts over SSH: probes GPU
  inventory (nvidia-smi / rocm-smi / sysctl), launches jobs detached
  (survives broker restarts), polls completion via done-marker files, and
  streams logs. No daemon is installed on target hosts - key-based SSH
  access is the only requirement. NVIDIA, AMD ROCm, and CPU-pool-only
  hosts are supported; hosts are hardware-agnostic (requirements are
  declared as GPU count, VRAM, tags - never hostnames).
- Everything else - `jobd submit`, `status`, `list`, `estimate`, `why`,
  `logs`, `cancel`, `move`, `lease`, `fence`, ... - is a thin client over
  the broker's HTTP API (`JOBD_URL`).

Agents talk to the same API through an MCP server (`jobd mcp`, stdio
JSON-RPC) exposing 19 tools: job_submit, job_status, job_wait, job_list,
job_estimate, job_cancel, job_move, job_logs, job_why_not_scheduled,
job_beat, hosts, devices, device_config, lease_acquire, lease_release,
lease_renew, fence_set, fence_clear, events.

## Watchdog and foreign-work protection

- Every job can carry `--deadline` (hard cap: TERM, then KILL after the
  grace window; job -> `timed_out`) and `--stall-after` (kill when the
  job stops beating: `jobd beat <id>` or `POST /v1/jobs/{id}/beat`).
- Leases can carry `--expires-in`: dead holders self-release at TTL.
- Probes report unmanaged compute processes per card
  (`nvidia-smi --query-compute-apps`, `rocm-smi --showpids`). The
  scheduler REFUSES to place work on a card occupied by foreign
  processes (`jobd why` answers `foreign_work` with the PID summary)
  unless the job sets `--allow-foreign`. Long-running servers that must
  share a card should take an `interruptible` lease.
- Occupancy verdicts carry the age of the probe that produced them: when
  a card's probe data goes stale (failed probe, or older than the
  staleness threshold), the scheduler refuses with `probe_stale` instead
  of inheriting a silent `foreign_work` block forever.
- `--notify <url>` (submit) adds a completion back-channel: on a terminal
  transition the broker POSTs `{job_id, state, exit_code, queue,
  submitter, ended_at, signature}` to that URL (5 attempts, 5s tick;
  delivery tracked as `notify_state`). Hermes webhook subscriptions are
  the intended consumer - an agent session wakes when its job finishes.
- MCP `job_wait {id, timeout_s (default 600), poll_s (default 3)}`: the
  agent blocks client-side until the job turns terminal (or the timeout
  elapses, returning the current state with `timed_out_wait`) instead of
  burning turns polling `job_status`.
- `jobd submit --cleanup-orphans` (API field `cleanup_orphans`, migration
  006): when the job ends, the broker TERMs - then KILLs after the grace
  window - the job's process group, so stray children don't linger as
  `foreign_work`. Opt-in per job: orphans left by jobs without the flag
  still show up as `foreign_work` and block admission. (The legacy
  `cleanup-orphans` value in `may_preempt_tags` still works for jobs
  submitted before the flag existed.)

## Quick start

```bash
go build -o jobd ./cmd/jobd

# start the broker (any one host)
GPUJOBD_TRANSPORT=ssh ./jobd serve --addr 0.0.0.0:7677 --db ~/.gpu-jobd/state.db

# register hosts (from anywhere that can reach the broker)
export JOBD_URL=http://broker-host:7677
./jobd hosts add gpu-box-1 user@gpu-box-1 --tags v100,linux
./jobd hosts add gpu-box-2 user@gpu-box-2 --tags r9700,linux

# submit work
./jobd submit --queue gpu --gpus 1 --vram 16g --est 45m -- bash -lc './train.sh'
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
- docs/api.md - the 16 verbs across HTTP, CLI, and MCP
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
