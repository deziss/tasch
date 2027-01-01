# User Guide

## Getting Started

```bash
tasch setup    # configure this node
tasch start    # start the scheduler
tasch nodes    # verify cluster — shows OS, arch, GPUs
```

## Commands

### `tasch nodes` — Cluster Status

Shows all workers with OS, architecture, CPU/memory specs, GPU vendor, model, and VRAM.

```
--- Cluster Nodes ---
Node: linux-gpu
  OS: linux | Arch: amd64 | Cores: 32 | Memory: 128000MB | GPUs: 2
    GPU 0: NVIDIA A100-SXM4-40GB (40960MB)
    GPU 1: NVIDIA A100-SXM4-40GB (40960MB)
    CUDA: 12.2

Node: mac-m2
  OS: darwin | Arch: arm64 | Cores: 24 | Memory: 96000MB | GPUs: 1
    GPU 0: Apple M2 Ultra (76800MB)

Node: win-intel
  OS: windows | Arch: amd64 | Cores: 16 | Memory: 32000MB | GPUs: 1
    GPU 0: Intel Arc A770 (16384MB)
```

`--groupby` summarises the fleet by one attribute — the way to check that the Windows pool you
just onboarded actually joined before submitting `--os windows` jobs:

```bash
tasch nodes --groupby os         # or arch, platform, os_family, os_product, os_is_server
```

```
windows/amd64 (1 node)
  16 cores, 32 GB, 1 GPU
linux/amd64   (4 nodes)
  128 cores, 512 GB, 6 GPUs
```

### `tasch jobs` — List Jobs

```bash
tasch jobs                     # all jobs
tasch jobs --state=RUNNING     # filter by state
tasch jobs --state=QUEUED
tasch jobs --state=FAILED
```

States: `QUEUED`, `RUNNING`, `COMPLETED`, `FAILED`, `CANCELLED`

### `tasch jobs submit` — Submit a Job

```bash
tasch jobs submit <cel_expression> <command> [flags]
```

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--priority` | `-p` | 10 | Lower = runs first |
| `--user` | `-u` | anonymous | Fairshare tracking |
| `--walltime` | `-w` | 0 | Max seconds (0 = unlimited) |
| `--gpus` | | 0 | GPUs required |
| `--cpus` | | 0 | CPU cores to reserve (0 = infer from the CEL requirement) |
| `--memory` | | 0 | Memory to reserve in MB (0 = infer from the CEL requirement) |
| `--os` | | | Pin the OS: `linux`, `windows`, `darwin` |
| `--arch` | | | Pin the CPU architecture: `amd64`, `arm64` |
| `--platform` | | | Shorthand for both: `windows/amd64`, `linux/arm64` |
| `--env` | `-e` | | KEY=VALUE (repeatable) |
| `--partition` | | default partition | Partition to run in |
| `--account` | | your first account | Account to charge; must be one you belong to |
| `--array` | | | Submit as an array: `"1-100"`, `"1-100%5"` (5 at a time), or `"1,4,7"` |
| `--depends-on` | | | Job IDs that must finish first |
| `--dependency-mode` | | `afterok` | Which outcome releases the job: `afterok`, `afterany`, `afternotok` |

With two arguments the first is the CEL requirement and the second the command. With one argument it
is the command, and any constraint comes from `--os`, `--arch` or `--platform`.

A requirement no node can ever satisfy is **rejected at submit time**, with what the cluster actually
has — no job sits in the queue waiting for hardware that does not exist:

```
$ tasch jobs submit --os freebsd -- "cmd"
requirement "ad.os == \"freebsd\"" can never match: no node in the cluster satisfies it
  os values: linux (4), windows (2), darwin (1)
```

Examples:
```bash
# Any node with at least 1 CPU
tasch jobs submit "ad.cpu_cores >= 1" "echo hello"

# NVIDIA GPU job
tasch jobs submit --gpus=2 --walltime=3600 \
  "ad.gpu_count >= 2 && ad.gpu_vendor == 'nvidia'" \
  "python train.py"

# AMD GPU job
tasch jobs submit "ad.gpu_vendor == 'amd'" "python train.py"

# Intel GPU job (Windows)
tasch jobs submit "ad.gpu_vendor == 'intel' && ad.os == 'windows'" "my_oneapi_app.exe"

# Pin to a platform without touching CEL
tasch jobs submit --platform linux/arm64 "./my_arm_app"

# Apple Metal job (macOS arm64)
tasch jobs submit --platform darwin/arm64 "./my_metal_app"

# Multi-resource constraint: 8 cores + 16 GB RAM + NVIDIA
tasch jobs submit \
  "ad.cpu_cores >= 8 && ad.total_memory_mb >= 16000 && ad.gpu_vendor == 'nvidia'" \
  --gpus=1 "python train.py"

# Pass env vars
tasch jobs submit --env="LR=0.001" --env="EPOCHS=50" \
  "ad.gpu_count >= 1" "python train.py"
```

**Auto-retry:** Failed jobs are automatically retried up to 3 times (configurable via `max_retries`) with exponential backoff (10s, 40s, 90s). After all retries, jobs go to the dead letter queue.

**GPU env binding:** The scheduler automatically injects the correct GPU visibility env var at dispatch time based on the worker's GPU vendor — no manual configuration required.

### `tasch jobs train` — Distributed Training

```bash
tasch jobs train <command> [flags]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--nodes` | 2 | Number of nodes |
| `--gpus-per-node` | 1 | GPUs per node |
| `--requirement` | `ad.gpu_count >= 1` | CEL expression |
| `--master-port` | 29500 | DDP coordination port |
| `--partition` | | Node pool to run in; the default partition if unset |
| `--account` | | Account to charge; your first account if unset |
| `--priority` | 0 | Job priority |
| `--user` | | Username |
| `--walltime` | 0 | Max seconds |
| `--env` | | KEY=VALUE (repeatable) |

Auto-injected env vars: `$RANK`, `$WORLD_SIZE`, `$MASTER_ADDR`, `$MASTER_PORT`, `$LOCAL_RANK`, `$NPROC_PER_NODE`.

```bash
tasch jobs train --nodes=4 --gpus-per-node=2 --walltime=7200 \
  --requirement="ad.gpu_count >= 2 && ad.gpu_vendor == 'nvidia'" \
  "torchrun \
    --nproc_per_node=\$NPROC_PER_NODE \
    --nnodes=\$WORLD_SIZE \
    --node_rank=\$RANK \
    --master_addr=\$MASTER_ADDR \
    --master_port=\$MASTER_PORT \
    train.py --data=/mnt/data/dataset"
```

Gang scheduling: waits for ALL N nodes before dispatching. If one rank fails, all siblings are cancelled. 5-minute timeout if nodes can't be found.

### `tasch jobs status <id>` — Job Details

Shows state, command, worker, timing, output, errors, and group ID for distributed jobs.

### `tasch jobs cancel <id>` — Cancel

Cancels QUEUED (removed from queue) or RUNNING (kill signal sent to worker).

### `tasch jobs logs <id>` — Stream Logs

```bash
tasch jobs logs <id>           # existing logs
tasch jobs logs <id> --follow  # live stream
```

### `tasch jobs failed` — Dead Letter Queue

Shows jobs that exhausted all retry attempts.

```bash
$ tasch jobs failed
--- Dead Letter Queue (2 jobs) ---
JOB_ID     USER       TRIES  ERROR
------------------------------------------------------------
a3f2b1c0   alice      3      exit status 1
b7e4d2f1   bob        3      walltime exceeded (300s)
```

### `tasch masters export` — Save a Master's State

Writes the state of a stopped master to one file, for the upgrade to a later version.

```bash
tasch stop
tasch masters export --output /backup/tasch.state
```

| Flag | Description |
|------|-------------|
| `--output`, `-o` | File to write (required) |
| `--force` | Replace the file if it exists |
| `--skip-unreadable` | Leave out records of `tasch.db` that cannot be read, and list them. Without it, the first one stops the export |

The file holds job environment variables, which may be secrets. See
[Exporting a master's state](SETUP.md#exporting-a-masters-state) for clusters and for what the file
contains.

---

## CEL Expression Reference

| Variable | Type | Description |
|----------|------|-------------|
| `ad.os` | string | `linux`, `darwin`, `windows` |
| `ad.architecture` | string | `amd64`, `arm64` |
| `ad.platform` | string | `os/arch` in one field, e.g. `windows/amd64` |
| `ad.os_family` | string | `linux`, `windows` or `darwin` |
| `ad.os_product` | string | lowercased, hyphenated: `windows-server-2022-datacenter`, `ubuntu`, `macos` |
| `ad.os_build` | string | OS build/version: Windows build number (`20348`), Linux release, macOS version |
| `ad.os_is_server` | bool | true on Windows Server / domain controllers and similar server SKUs |
| `ad.cpu_cores` | int | Logical CPU count |
| `ad.total_memory_mb` | int | Total RAM in MB |
| `ad.gpu_count` | int | Number of GPUs (0 if none) |
| `ad.gpu_vendor` | string | `nvidia`, `amd`, `intel`, `apple`, or empty |
| `ad.gpu_memory_mb` | list | Per-GPU VRAM in MB |
| `ad.cuda_version` | string | CUDA version (NVIDIA only) |
| `ad.rocm_version` | string | ROCm version (AMD only) |
| `ad.host_type` | string | `container` or `vm_or_baremetal` |

Operators: `==`, `!=`, `>=`, `<=`, `>`, `<`, `&&`, `||`, `!`

Missing fields → `false` (non-match), not error.

### Common CEL Patterns

```bash
# Linux NVIDIA nodes only
"ad.gpu_vendor == 'nvidia' && ad.os == 'linux'"

# High-memory nodes (64 GB+)
"ad.total_memory_mb >= 65536"

# GPU with at least 40 GB VRAM
"ad.gpu_count >= 1 && ad.gpu_memory_mb[0] >= 40000"

# Any ARM64 node
"ad.architecture == 'arm64'"

# CPU-only nodes (no GPU required)
"ad.cpu_cores >= 4"

# Windows nodes with Intel GPU
"ad.os == 'windows' && ad.gpu_vendor == 'intel'"
```

---

## Reliability Features

### Job Retry
Failed jobs auto-retry up to `max_retries` (default 3) with exponential backoff. After all retries, moved to dead letter queue. Distributed training jobs do NOT retry — if one rank fails, all siblings are cancelled.

### Dispatch Handshake
After receiving a job on its dispatch stream, a worker calls the `AcknowledgeStart` RPC. If the master receives no acknowledgement within 10 seconds, the job is automatically re-queued. This prevents silent job loss due to network issues.

### Persistence
All jobs persisted to `tasch.db` in the state directory: `/var/lib/tasch` (Linux package
install), `%ProgramData%\tasch` (Windows service), or `~/.tasch` for a user-local node.
`TASCH_DATA_DIR` overrides it.

Jobs are saved before Tasch confirms them, so a crash of the master does not lose them. After a restart,
queued jobs and waiting retries continue, and workers reclaim the jobs they are still running. A running
job that no worker claims is marked FAILED, or queued again if it had never started.

"The change could not be confirmed as saved" means the outcome is unknown: the job may or may not exist.
Check the job ID in the message with `tasch jobs status` before submitting again.

---

## System-wide Installation (Service)

`tasch service` installs the node as a boot-start service on every supported OS: the service
control manager on Windows, the hardened systemd unit on Linux.

```bash
tasch service install     # Windows: requires an elevated prompt; Linux: sudo
tasch service start
tasch service status      # works unelevated; says where the log is
tasch service stop        # drains running jobs first (drain_timeout)
tasch service uninstall
```

On Windows the service gets delayed auto-start, crash-recovery actions, and a preshutdown
timeout derived from `drain_timeout`, so a reboot drains instead of killing jobs at the SCM's
default 30 seconds. On Linux the unit ships with the cpu, memory and pids controller
delegation, which is what makes per-job `--cpus`/`--memory` limits real.

Paths differ by OS and install mode:

| | Linux (package) | Windows (service) | user-local (any OS) |
|---|---|---|---|
| Config | `/etc/tasch/config.yaml` | `%ProgramData%\tasch\config.yaml` | `~/.tasch/config.yaml` |
| State/DB | `/var/lib/tasch/` | `%ProgramData%\tasch\` | `~/.tasch/` |
| Binary | `/usr/bin/tasch` | install location | `dist/bin/` |

`TASCH_DATA_DIR` overrides the state directory everywhere.

## Troubleshooting a Node

```bash
tasch doctor                       # DNS → gRPC port → gossip UDP → TLS → clock, in order
tasch doctor --master 10.0.0.5:50051
tasch doctor --json                # for deployment scripts
```

`doctor` exits non-zero with a distinct code per cause (1 config, 2 port blocked, 3 DNS,
4 gossip, 5 TLS) and names the machine to fix — in a cross-OS cluster that is usually the
master, not the node reporting the problem.

```bash
tasch firewall show                # the rules this node needs, changed nothing
tasch firewall open                # apply them, scoped to the cluster subnet
tasch firewall list / close
```

Rules are scoped to the cluster's subnet; an unscoped rule is refused without `--allow-any`,
and the Public profile is never touched. Windows uses `New-NetFirewallRule`, Linux emits
`firewall-cmd` rich rules; raw nftables/iptables hosts get the commands printed rather than
have their rule sets edited underneath them.

```bash
tasch token set                    # store the master token (no echo); DPAPI-encrypted on Windows
tasch token status                 # how it is stored — never the value
tasch token clear
```

The token lives in the state directory, not in `config.yaml`; the config keeps only a
reference such as `client_token: dpapi:master01`. A service running as a different account
should use `TASCH_AUTH_TOKEN` in that account's environment instead.

---

## Reliability Reference

### Circuit Breaker
If a worker fails 3 consecutive jobs, it's blocked from receiving new jobs for 5 minutes. Resets on first success.

### GPU Tracking
Master tracks allocated GPUs, CPU cores, and memory per node. Prevents dispatching more resources than available, even during concurrent dispatch cycles.

### Queue Limits
Max `max_queue_size` jobs in queue (default 10,000). New submissions rejected with error when full.

### Graceful Drain
`tasch stop` → master stops accepting new jobs → waits up to `drain_timeout` seconds for running jobs to finish → then shuts down.

### Health Checks
- `/health` — liveness (503 if the scheduling loop has stalled)
- `/ready` — readiness (member count, queue depth, drain status)
- `/metrics` — Prometheus metrics

### Prometheus Metrics
| Metric | Type |
|--------|------|
| `tasch_jobs_submitted_total` | Counter (by user) |
| `tasch_jobs_completed_total` | Counter (by user, status) |
| `tasch_queue_depth` | Gauge |
| `tasch_running_jobs` | Gauge |
| `tasch_cluster_nodes` | Gauge |
| `tasch_dispatch_duration_seconds` | Histogram |
| `tasch_job_duration_seconds` | Histogram (by user, status) |
| `tasch_groups_pending` | Gauge |
| `tasch_walltime_kills_total` | Counter |
| `tasch_worker_lost_total` | Counter |

## Node Maintenance

Take a node out of scheduling rotation without killing its worker:

```bash
tasch nodes cordon gpu-node-1 --reason "kernel upgrade"   # no new jobs; running jobs finish
tasch nodes drain  gpu-node-1 --reason "reboot"           # also cancel what is running
tasch nodes uncordon gpu-node-1                           # back into service
```

`tasch nodes` shows each node's scheduling state, so a full queue against an idle cluster is
diagnosable without reading the master's logs:

```
Node: gpu-node-1  [CORDONED]
  OS: linux | Arch: amd64 | Cores: 128 | Memory: 1031000MB | GPUs: 8
  Running: 2 job(s) | GPUs in use: 4/8
  Cordoned: kernel upgrade
```

A node may also show `[CIRCUIT-BROKEN]`, which is automatic and temporary — the scheduler
blocks a node after repeated infrastructure failures and retries it on its own. A cordon is
deliberate and lasts until you lift it, surviving master restarts.

Cordoning requires an `admin` principal, since it affects everyone's work rather than the
caller's own. Draining cancels running jobs without retrying them, so it deliberately loses
their work — prefer `cordon` when you can wait.
