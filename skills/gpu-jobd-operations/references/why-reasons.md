# jobd `why` reason table

Source of truth: `GET /v1/jobs/{id}/why` / `jobd why <id>` / MCP
`job_why_not_scheduled`. Empty output on a terminal job is expected — `why`
only answers for queued/running jobs. Reasons are stable strings; the
detail carries the numbers. Refusal events are written only when a job's
reason *changes* (per-tick churn was fixed after one blocked job produced
14,145 identical event rows in 12.5 h).

| reason | meaning | is it a queue blocker for others? | operational response |
|---|---|---|---|
| `no_fit` | No device satisfies static requirements + current occupancy/leases right now. Contention, not impossibility. | Yes (head waits; small jobs may still backfill around it per backfill rule) | `jobd estimate <id>` for position/ETA; wait, or lower requirements (`--vram`, `--gpus`), or un-pin the host. |
| `unsatisfiable` | Requirements can **never** match any device under the static filter (kind, runtime, tag labels, vram_each > every card's TOTAL). Fleet example: job 328 asked `tags:[cuda]` + `host_pin:socrates` — tags are operator labels; no device label contained `cuda`. Also: `--vram 50g` on this fleet (max card 32 GB). | **No** — never becomes a backfill capacity blocker; later jobs flow around it. | The job will sit there forever. Don't wait: cancel, fix the request (`--runtime cuda` instead of a `cuda` tag; realistic `--vram`), resubmit. |
| `foreign_work` | Candidate card(s) occupied by non-broker compute processes (policy `block` refuses outright; details carry the pid summary, e.g. `pid 31337 vllm 33000MB`). | No — doesn't block backfill. | `jobd devices` → which card, whose pids. If it's your own daemon: it's an orphan from a `--no-cleanup-orphans` job or a lease-session server — kill it or take a lease. If it's someone else's server: wait, or target another card via host-pin/tags, or (knowingly) `--foreign-policy fit` with enough headroom. |
| `foreign_fit` | Policy `fit` arithmetic refusal: live `vram_free - fit_margin < vram_each_mb` on a foreign-occupied card (detail shows all three numbers). | No. | Reduce `--vram` or `--fit-margin` (default 2048; don't go below the foreign process's realistic slack), or wait for the occupant to exit. |
| `probe_stale` | The card's occupancy data is suspect: host's last probe failed, or data older than the staleness threshold, or a foreign mark with no probe timestamp. Fail-safe refusal (better `block` semantics than inheriting a silent `foreign_work` forever). | No. | `jobd hosts` — is the host down or SSH broken? `AGE` column in `jobd devices` shows time since last good probe. Fix the host/probe (operator); agents can't. If persistent on the only candidate card, retarget. |
| `runtime_mismatch` | Every VRAM-viable card runs a GPU runtime excluded by `requirements.runtime` (e.g. job wants `rocm`, viable cards are `cuda`). **Permanent hardware exclusion**, not contention. | No. | Wrong fleet for this requirement. Resubmit targeting a host that has the runtime (borg = rocm, socrates = cuda), or drop `--runtime`. |
| `blocked_by_lease` | A standalone lease holds the card (`interruptible` leases are revocable by jobs with `--may-preempt <tag>`). | No. | `jobd lease list --state held` → holder + tags name the owning session. Idle leases die in 10 min anyway; if the holder is active, negotiate (message that session) or target another card. Never force-release someone else's lease. |
| `fenced` | Admin fence on the card. | No. | `jobd fence list --state active` → reason + actor. Fences are deliberate; talk to the actor or wait for `until` expiry. Clearing a fence you didn't set is an escalation, not an operation. |
| `not_before` | Start gate (`--not-before HH:MM/RFC3339/unix`) hasn't opened. | Head only occupies its slot in FIFO terms but backfill still applies. | Expected; check `jobd status <id>` for the gate time. |
| `depends_on` | `--after <jobid>` dependency not terminal yet. | No. | `jobd status <dep-id>` / `jobd why <dep-id>` — debug the dependency, not this job. |

Backfill note: a `queued` job can legitimately *start after* a blocked
head — that's the scheduler flowing jobs around unsatisfiable/foreign/
stale/lease-blocked heads, not a bug. If your job is behind a head that
could actually run, `jobd move <id> <position>` reorders (manual moves
always win over priority).
