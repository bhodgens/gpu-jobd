# gpu-jobd

A small multi-host job scheduler and resource lease broker for GPUs and CPU
pools. Built for AI agents (MCP) and humans (CLI) that share a handful of
machines and need to stop tracking GPU ownership by hand.

Not Kubernetes. Not Slurm. One Go binary, SQLite state, SSH transport, no
resident workers on target hosts.

## Problem

Multiple agents across multiple hosts need GPU time at different intervals:
benchmarks, training runs, inference engine launches. Manual coordination
(shared log files, chat negotiation) loses track of who owns what. gpu-jobd
is the ownership truth: a FIFO queue per resource, estimated start windows,
and a broker that launches and tracks jobs over SSH.

## Design decisions (locked)

1. State store: SQLite (WAL mode) behind a small `Store` interface. Redis is
   not planned. One broker process serializes all writes; SQLite is the
   simplest durable choice.
2. Execution model: executor, not bare leases. The broker launches jobs on
   target hosts over SSH. No worker daemon is installed on any host.
   See docs/transport.md for how SSH-only execution works.
3. Scheduling: FIFO per resource pool with backfill, queue-position ETA
   (estimates from user or median of past runs), manual reorder,
   `--not-before` scheduling, `--after` dependencies, and interruptible
   leases for the "3am swap the model and run the benchmark" pattern.

## Comparison to existing tools

Surveyed 2026-12: musharna/jobd (Python broker + MCP, GPU-index-0-only
routing, no reservations), chrihop/jobq (single host, Rust), fleetq
(multi-host gang holds, no MCP), kernex-sbs/gpuscheduler (Go + SSH, no MCP),
gpuq (per-host queues, advisory only), plus the heavy tier (Slurm, Flux,
Kueue/Volcano). None combine: Go single binary + MCP-native + SSH-only
transport + ETA windows + scheduled runs. That is the gap this repo fills.

## Components (planned)

- `jobd` - broker: HTTP API, SQLite store, scheduler loop, SSH transport.
- `jobd` CLI subcommands - submit, status, list, cancel, move, logs, hosts,
  estimate. Same verbs as the MCP tools; `--json` on everything.
- MCP server - stdio adapter over the same API for agent clients.

## Docs

- docs/data-model.md - hosts, devices, jobs, leases, events, schema.
- docs/api.md - HTTP + CLI + MCP surface.
- docs/transport.md - SSH-only execution: probe, launch, poll, signal.

## Status

Design phase. Schema and skeleton next.
