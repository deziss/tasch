# Architecture

## Overview

Single `tasch` binary operates as master, worker, or both based on config. Runs natively on Linux, Windows, and macOS (amd64 and arm64).

```
┌───────────────────────────────────────────────────────────┐
│                   CLI Commands                             │
│     tasch nodes · tasch jobs submit · tasch jobs train     │
└──────────────────────────┬────────────────────────────────┘
                           │ gRPC (optional TLS)
┌──────────────────────────▼────────────────────────────────┐
│                    Master Scheduler                        │
│                                                            │
│  gRPC Server (8 RPCs)    ·  BoltDB, saved before reply    │
│  Min-Heap Queue          ·  Fairshare Calculator           │
│  CEL Matchmaker          ·  Circuit Breaker                │
│  Gang Scheduler          ·  Multi-Resource Tracker         │
│  Walltime Enforcer       ·  Job Retry + Dead Letters       │
│  Dispatch Handshake      ·  Prometheus Metrics             │
│  Dispatch streams        ·  Health: /health /ready        │
│  Gossip Discovery + Worker Loss Detection                  │
└──────────────────────────┬────────────────────────────────┘
                           │ gRPC dispatch stream (auto-reconnect) + Gossip
              ┌────────────┼────────────┬───────────────┐
              ▼            ▼            ▼               ▼
         ┌─────────┐ ┌─────────┐ ┌─────────┐ ┌─────────────┐
         │ Linux   │ │ Linux   │ │ macOS   │ │ Windows     │
         │ amd64   │ │ arm64   │ │ arm64   │ │ amd64/arm64 │
         │ NVIDIA  │ │ Tegra   │ │ Metal   │ │ Intel/AMD   │
         │ AMD     │ │ AMD     │ │         │ │ Qualcomm    │
         └─────────┘ └─────────┘ └─────────┘ └─────────────┘
```

## Protocol Layers

| Protocol | Default Port | Purpose |
|----------|-------------|---------|
| Memberlist (SWIM) | 7946 | Node discovery + ClassAd broadcast + failure detection |
| gRPC dispatch stream | 50051 | Per-node job dispatch + cancel signals (auto-reconnect, authenticated) |
| gRPC (HTTP/2) | 50051 | CLI commands + worker result reporting (keepalive + TLS) |
| HTTP | 9090 | Health checks + Prometheus metrics + dispatch handshake |

## Dispatch Loop (1s cycle)

```
Phase 0: Gang-schedule PENDING distributed groups (5 min timeout)
Phase 1: Match top-priority single job (circuit breaker + multi-resource check)
Phase 2: Backfill lower-priority jobs on idle nodes
```

Each cycle updates Prometheus gauges: queue depth, running jobs, cluster nodes, pending groups.

## Dispatch Handshake

After a job is dispatched, the master registers it in `dispatchPending`. When the worker receives the job and begins execution, it calls the `AcknowledgeStart` RPC. If no acknowledgement arrives within **10 seconds**, the `dispatchTimeoutEnforcer` loop re-queues the job as `QUEUED`.

This prevents silent job loss when a worker receives a dispatch message but fails to start execution (e.g., crash, network partition, resource exhaustion).

## GPU Detection (Cross-Platform)

| OS | GPU Vendors | Detection Method |
|----|-------------|-----------------|
| Linux amd64/arm64 | NVIDIA, AMD, Jetson Tegra | `nvidia-smi`, `rocm-smi`, `/sys/...` |
| Windows amd64/arm64 | NVIDIA, AMD, Intel, Qualcomm | WMI `Win32_VideoController`, `nvidia-smi.exe` |
| macOS amd64/arm64 | Apple Metal, AMD eGPU | `system_profiler SPDisplaysDataType`, `sysctl hw.memsize` |

Platform-specific logic is isolated using Go build tags:
```
profiler_linux.go        //go:build linux
profiler_windows.go      //go:build windows
profiler_darwin.go       //go:build darwin
profiler_fallback.go     //go:build !linux && !windows && !darwin
```

## OS-Aware GPU Env Binding

At dispatch time, the master injects the correct GPU visibility env var into the job's environment based on the **target worker's** GPU vendor (from its ClassAd):

| Vendor | Env Var Injected |
|--------|-----------------|
| NVIDIA | `CUDA_VISIBLE_DEVICES=0,1,...` |
| AMD | `HIP_VISIBLE_DEVICES=0,1,...` |
| Intel | `ONEAPI_DEVICE_SELECTOR=level_zero:0,1,...` + `SYCL_DEVICE_FILTER` |
| Apple | `METAL_DEVICE_INDEX=0` |

## Platform-Agnostic Worker Execution

One dispatch path, one job loop; only the boundary with the OS differs. The worker never branches on
the OS it is running on, and a job's submitter never has to know where it will land.

Two things cross the boundary:

1. **Command builder** (`exec_unix.go` / `exec_windows.go`) turns a job's command string into an
   argument vector. `shell` in the config picks `sh -c`, `bash -c`, `cmd /c` or `powershell -c`, and
   the worker's platform default applies when the submitter named no shell. A submitter on a Windows
   laptop can therefore run a PowerShell script on a Linux worker by naming `powershell` and letting
   placement put the job on the one Windows node.
2. **Confinement** is where the platforms genuinely differ, and Tasch does not pretend otherwise:

   | | Linux | Windows |
   |---|---|---|
   | Mechanism | cgroup v2 (`Delegate=` in the unit) | Job Object |
   | Memory | enforced, OOM-killed outside the job | enforced, but no OOM killer — the job fails inside itself |
   | PIDs | `pids.max` | `JOB_OBJECT_LIMIT_ACTIVE_PROCESS` |
   | CPU | `cpu.max` quota | no CPU quota is available |
   | Tree kill | cgroup membership | `KILL_ON_JOB_CLOSE` |

   Windows processes are created suspended, assigned to the job object, and only then resumed. The
   ordering is load-bearing: a process can be spawned into the parent's job in the window between
   being created and being assigned, which is how a job escapes confinement.

   Because `WasOOMKilled()` has no Windows equivalent, the worker logs what job objects do and do not
   enforce at startup rather than reporting a false OOM or staying silent.

## Placement Across Operating Systems

In a mixed fleet "run this on a node with a GPU" is frequently unsatisfiable for a reason the submitter
can see and the scheduler cannot act on: a CUDA binary on an AMD or a Windows node. So placement
attributes are first-class and checked in two places:

- **Client-side**, `internal/cli/placement.go` composes `--os`, `--arch` and `--platform` into the
  same CEL expression a hand-written requirement produces, refusing a flag that contradicts the
  expression rather than producing an expression that can never be true.
- **Master-side**, `matchmaker.Satisfiable` rejects a requirement no node can satisfy *at submit
  time*, with the values the fleet does advertise. Without it a typo like `ad.os == "freebsd"`
  compiles, submits successfully, and leaves the job queued forever.

The check deliberately abstains when the fleet has not reported the attribute yet. A cluster that
started sixty seconds ago has not had every node gossip its ClassAd, and rejecting a valid Windows
requirement during that window would be worse than letting it queue for a few seconds.


Worker subprocess creation is handled by build-tag-selected helpers:
- `exec_unix.go` (`//go:build !windows`): `sh -c <command>`
- `exec_windows.go` (`//go:build windows`): `cmd.exe /d /c <command>` with `HideWindow: true` (no popup console)

## Multi-Resource Tracking

The `gpuTracker` struct tracks 3 resource dimensions per worker node:

```
Allocate(node, gpus, cpus, memoryMB)
Release(node, gpus, cpus, memoryMB)
AvailableGPUs(node, total) → int
AvailableCPUs(node, totalCores) → int
AvailableMemory(node, totalMB) → int
```

Resources are parsed from the CEL expression at submit time via `parseCELRequirement()`:
- `cpu_cores >= N` → sets `CPUsRequired`
- `total_memory_mb >= N` → sets `MemoryRequiredMB`
- `--gpus` flag → sets `GPUsRequired`

## Persistence (BoltDB)

`~/.tasch/tasch.db` — 4 buckets:

| Bucket | Contents |
|--------|----------|
| `jobs` | All jobs (any state) |
| `groups` | Distributed job groups |
| `fairshare` | Per-user usage counters |
| `dead_letters` | Jobs that exhausted all retries |

Write path: scheduler change → `OnJobChange`/`OnGroupChange` hook → `store.Writer` → BoltDB.

- The hooks run under the scheduler's lock and only record the change, so they never wait for the disk.
- The writer saves everything waiting in one transaction, always with each record's latest state. Many
  clients therefore share one disk write.
- Handlers call `confirmSaved` before they answer. Dispatches are saved before they are sent.
- Changes that belong together, such as a gang's ranks and its group, are wrapped in
  `Writer.Together` and never split over two transactions.
- If a save fails, callers get `Unavailable` with the job ID, the writer retries every second, and until
  it succeeds the master accepts and dispatches nothing and `/ready` returns 503.

On restart: see [Master Restart](#master-restart).

## Job Retry

```
Job fails → RetryCount < MaxRetries?
  Yes → QUEUED again, not before retryCount² × 10s from now (saved, so a restart keeps it)
  No  → save to dead_letters bucket → mark FAILED
```

Distributed training jobs (GroupID set) never retry — one rank failure cancels all siblings.

## Circuit Breaker

Per-worker consecutive failure tracking:
- 3+ consecutive failures → worker blocked for 5 minutes
- Success resets counter
- Dispatch loop skips blocked workers

**Exclusions** (do not count as failures):
- Jobs cancelled by user
- Jobs killed by walltime enforcer
- Same job ID failing consecutively on the same node (poison-pill protection)

## Graceful Shutdown

```
SIGTERM received
  → draining = true (reject new submissions)
  → wait up to drain_timeout for running jobs
  → cancel worker
  → cancel master (gRPC graceful stop + close dispatch streams + shut down HTTP + drain+close BoltDB)
  → remove PID file

tasch stop:
  → SIGTERM → wait 15s → SIGKILL if stuck
```

## Package Layout

```
cmd/tasch/main.go              # Entry point + Cobra root
internal/
  config/                      # Config YAML + TLS + env overrides
  setup/                       # Interactive wizard
  store/store.go               # BoltDB persistence (4 buckets)
  daemon/
    *.go                       # Master, one file per concern: submit, scheduling, dispatch, gangs, startup
    worker.go                  # Executor + dispatch stream reconnect + gRPC keepalive + handshake
    exec_unix.go               # sh -c command builder (linux/darwin/etc.)
    exec_windows.go            # cmd.exe /d /c builder (hidden window)
    cgroup_windows.go          # Job Object confinement: memory + PID ceilings, tree kill
    service.go                 # Shared service lifecycle (ServiceNode, drain, ServiceOptions)
    service_windows.go         # SCM handler + install  (//go:build windows)
    service_linux.go           # Installs the shipped systemd unit  (//go:build linux)
    scm_windows.go             # Least-privilege SCM access for read-only status
    metrics.go                 # Prometheus metric definitions
    stop.go                    # PID-based stop with SIGKILL fallback
  cli/
    jobs.go                    # tasch jobs * commands + dead letters
    nodes.go                   # tasch nodes, --groupby
    placement.go               # --os/--arch/--platform composed into the CEL requirement
    connect.go                 # gRPC client from config
  onboard/                     # tasch doctor + tasch firewall
    probes.go                  # DNS / TCP / UDP / TLS probes, hints that name the machine
    time_*.go                  # Time-sync check per OS (w32tm, timedatectl, systemsetup)
    firewall_*.go              # Scoped inbound rules, planned and applied per platform
  secret/                      # Where a node's access token lives, outside config.yaml
    protect_windows.go         # DPAPI, current user  (//go:build windows)
    protect_other.go           # 0600 file; no OS facility exists  (//go:build !windows)
  config/
    statedir.go (+_windows/_other)  # %ProgramData%\tasch | /var/lib/tasch | ~/.tasch
  logging/                     # Log file + size-bounded rotation
pkg/
  profiler/
    profiler.go                # Shared ClassAd struct + profiling + gossip size fitting
    profiler_linux.go          # NVIDIA + AMD + Jetson detection
    profiler_windows.go        # WMI/PowerShell detection
    profiler_darwin.go         # Apple Metal + Unified Memory detection
    profiler_fallback.go       # Stub for unsupported OS
  scheduler/                   # Min-heap, Job/JobGroup, hooks, fairshare
  matchmaker/                  # Google CEL evaluator
  discovery/                   # Memberlist + EventHooks
  workspace/                   # Experimental container workspaces
```

## Master Restart

A master restart does not stop the cluster's work.

1. QUEUED jobs are re-enqueued from BoltDB. Jobs that were RUNNING are held in that state rather
   than failed.
2. Each worker re-establishes its dispatch stream and reports the jobs it is currently executing,
   with the attempt number from the dispatch that started them.
3. The master adopts those jobs: it restores them to RUNNING on that node, keeps their existing
   attempt so the eventual result is not mistaken for a stale one, and re-books their CPU,
   memory, and GPU allocations. It refuses a claim for an attempt that has already ended or
   been replaced, and tells the worker to stop it.
4. After a 90-second grace period, any job still RUNNING that no worker claimed is failed, or
   queued again if no worker ever confirmed starting it. Ranks of a distributed job are failed in
   both cases, because they only start together. The test is adoption, not connectivity — a worker that reconnects without claiming a job is
   telling the master it is not running it.

Workers also rejoin the gossip cluster when their dispatch stream reconnects, and check every 30
seconds that they are still in touch with the master. Until a worker has rejoined, the master does
not know its hardware and sends it nothing new.

This replaces the previous behaviour, which marked every RUNNING job FAILED without contacting
anyone. The workers kept executing regardless, so the new master's empty resource accounting
believed those nodes were idle and immediately oversubscribed them, and when a job did finish its
result was discarded because the master no longer had a record of it.

The mechanism relies on the worker outliving the master, so it applies to separate master and
worker processes. In `role: both` a single process holds both, and killing it leaves the job's
processes orphaned with nobody to report them.
