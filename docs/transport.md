# Transport: SSH-only execution

The broker launches, tracks, and kills jobs on remote hosts with no resident
worker daemon. Every interaction is one SSH operation against a persistent
connection.

## Why SSH and not mosh

Mosh is a terminal-emulator protocol over UDP for roaming interactive
sessions. It does not support non-interactive use, pipes, or port forwarding
(upstream docs and issue #597), and it still uses SSH for setup. It solves
"human laptop roams networks mid-session", which is not a broker problem.
Human convenience path: run long jobs in tmux and attach with mosh - outside
the broker's control path.

## Implementation

Use `golang.org/x/crypto/ssh`. Keep one authenticated connection per host
with keepalives; reuse it for every session. Do not shell out to the ssh
binary (no per-user config coupling, no handshake cost per poll).

Prerequisites per host: key-based SSH auth for the broker's user; job
scripts/models present on the host (shared filesystem or existing sync);
nothing else.

## The four operations

### probe (inventory)

Run every `probe_interval_s` (default 60s) per host, per runtime. Every
GPU-tool query runs under a bounded `timeout 15` (issue #9: a hung
`rocm-smi --showpids` froze the whole probe session on borg for 10h); a
killed query echoes the `==PROBE_TIMEOUT==` sentinel for its section, which
the aggregator maps to nil = UNKNOWN occupancy — never the authoritative
clean an empty answer means:

    nvidia-smi --query-gpu=index,name,memory.total,memory.free \
      --format=csv,noheader,nounits
    rocm-smi --showmeminfo vram --json   # or sysfs for AMD without rocm-smi
    rocm-smi --showproductname --json    # merged by card key: Card Series ->
                                         # model, GFX Version -> DeviceReport.Arch
                                         # (brief O: the arch:<x> auto-tag —
                                         # gfx1201 on the R9700, gfx1151 on
                                         # Strix; absent -> the scheduler's
                                         # model table falls back, unknown
                                         # models derive no arch)
    sysctl hw.ncpu hw.memsize            # /proc equivalents on Linux
    cat /proc/loadavg (first field)      # or sysctl -n vm.loadavg: host load1
                                         # (brief T lease-activity evidence;
                                         # absent -> -1 / NULL in the store)

Probe order is what numbers the device keys (`host:0`, `gpu0`, `card0`) —
and probe order changes when hardware changes (the socrates renumbering).
That is why device keys are identity-only (leases/logs) and job targeting
is capability-based (requirements model/arch/runtime); see
docs/data-model.md "Selection model".

Unreachable probe = host state `unreachable`; its devices stop admitting new
jobs but running jobs keep their state (they may still be alive; poll will
find out).

### launch (detached)

    ssh host 'setsid nohup <command> >> <log> 2>&1 & echo $!'

The scheduler joins the job's argv into `<command>` with POSIX quoting of
every element (single quotes, `'` escaped as `'\''`), so the remote shell
re-parses exactly the submitted vector. A bare space-join silently
truncated `["bash","-lc","echo hello world"]` to `bash -lc echo ...`
(incident job 326: multi-word scripts ran their first word only, exiting
0).

Record the remote PID. Detachment is required: a dropped broker connection
must not kill the job. Log path is broker-chosen: `~/.gpu-jobd/logs/<jobid>.log`.

### poll (completion + logs)

    ssh host 'kill -0 <pid> 2>/dev/null && echo running || echo gone'
    ssh host 'tail -c +<offset> <log>'    # incremental log read-back

One cheap round trip per poll on the pooled connection. A done-marker file
written by the job wrapper (exit code + end time) removes the final-state
race between "process gone" and "exit code known".

    ssh host 'cat ~/.gpu-jobd/logs/<jobid>.done'   # exit=NN ended=...

### signal (cancel / preempt)

    ssh host 'kill -TERM <pid>'     # grace window
    ssh host 'kill -KILL <pid>'     # after grace
    ssh host 'kill -USR1 <pid>'     # checkpoint-request for preemption flow

## Race conditions to handle explicitly

1. PID reuse: gate poll on the done-marker first, PID liveness second.
2. Job outlives probe outage: `unreachable` never marks jobs failed; only
   transport evidence (marker file, PID gone) changes job state.
3. Broker restart: on startup, reconcile - poll every job in `running` for
   its marker/PID; anything confirmed gone without a marker is `failed`
   with reason `orphaned`.

## Interface

```go
type Transport interface {
    Probe(ctx, host) (DeviceInventory, error)
    Launch(ctx, host, cmd, logPath) (pid int, err error)
    Poll(ctx, host, pid) (JobRuntime, error)   // running | exited{code} | gone
    ReadLog(ctx, host, logPath, offset) ([]byte, error)
    Signal(ctx, host, pid, sig) error
}
```

v1 ships `SSHTransport`. A resident-worker implementation (push heartbeats,
streaming logs) is a later transport behind the same interface; hosts opt in
per-host, no broker redesign.
