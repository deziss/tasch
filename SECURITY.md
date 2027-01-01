# Security

## Current status: alpha

Tasch's core function is "accept a command string over the network and run it in a shell on
other machines." Authentication, transport encryption and per-job isolation exist, but **all of
them are off by default**: a cluster nobody has configured is open to anyone who can reach it.
Read this before deploying.

## What is exposed

| Port | Service | Encryption | Authentication |
|------|---------|-----------|----------------|
| 50051 | gRPC — submit, cancel, list, logs, dispatch | optional TLS / mTLS | token, off by default |
| 7946 | memberlist gossip — cluster membership | optional, off by default | shared key, off by default |
| 9090 | HTTP — `/metrics`, `/health`, `/ready` | **none** | none; read-only |
| 8080 | HTTP API, MCP and workspaces — only if `api.enabled` or `workspace.enabled`; loopback by default | optional TLS (`api.tls`) | the same tokens as gRPC |
| 8300 | Raft between masters — only with several masters | **none** | **none** |
| 8888–8988, 8443–8543 | JupyterLab and VS Code — only if `workspace.enabled`; bound to `workspace.host_address`, loopback by default | **none** | generated token per workspace |

### Consequences you should assume are true

- **Remote code execution.** With `auth.enabled` off, any host that can reach `:50051` can
  submit a job, and the worker runs it via `sh -c` as the `tasch` service user. Turn
  authentication on.
- **No filesystem isolation with `sandbox.mode: none`**, which is the default. A job runs as
  the service account, shares that account's filesystem and network, and can read anything the
  account can — including Tasch's config file, TLS key and job database. CPU, memory and process
  limits apply only where the worker has a delegated cgroup (see "What is enforced"), and
  confinement is not isolation. **With the sandbox
  off, treat the ability to submit a job as equivalent to a shell on every worker.** Turning
  `sandbox.mode` on is what changes this; see "What is isolated" below.
- **Job tampering, with auth off.** `CancelJob`, `GetJobStatus`, and `StreamLogs` take a job
  ID, and `ReportResult` is accepted from anyone, so results and resource accounting can be
  forged. With auth on, the first three are limited to the job's owner and administrators, and
  only `worker` and `admin` tokens may receive dispatches or report results. Worker tokens are not
  tied to one node, so a stolen worker token can act as any worker.
- **Several masters.** Raft traffic is unencrypted and unauthenticated. Anyone who can reach port
  8300 can read or rewrite cluster state. This mode is experimental; keep the port private.
- **Workspaces.** Access to Docker amounts to root on the master. They are experimental and off by
  default; see [docs/WORKSPACE_LIFECYCLE.md](docs/WORKSPACE_LIFECYCLE.md).
- **Web pages, with auth off.** Requests from other origins are refused, but a page that re-points its
  own host name at this address (DNS rebinding) is not recognised as one. Turn authentication on if
  a browser can reach the HTTP API.
- **Cluster join, without a gossip key.** Any host can join, advertise fabricated resources,
  and be selected as a dispatch target.
- **Secrets at rest.** Job environment variables are stored in BoltDB as plaintext JSON. With
  the sandbox off, every job runs as the `tasch` user that owns that file, so any submitted job
  can read every other job's stored secrets. Both sandbox modes hide the state directory and the
  files holding Tasch's own credentials, which closes this — but the file itself is still plaintext, so
  anyone with shell access to the node reads it.

## What is enforced

Since v0.9.0, a job's reservations are real limits on Linux, applied through a cgroup v2
subtree the daemon creates per job:

- `--cpus` becomes a `cpu.max` quota.
- `--memory` becomes a hard `memory.max`. Exceeding it kills the job with a stated reason
  rather than an opaque "killed".
- Every job gets a process cap (`max_pids_per_job`, default 4096) whether or not it reserved
  anything, so a fork bomb cannot take the worker and its co-tenant jobs down.

This requires the daemon to own a delegated cgroup. The shipped systemd unit sets
`Delegate=cpu memory pids`. Run `tasch start` outside systemd, or in a container without a
delegated subtree, and the worker logs a warning at startup and runs jobs **unconfined** —
check for that line before assuming limits apply.

GPUs are not covered: cgroup v2 has no GPU controller, so `CUDA_VISIBLE_DEVICES` remains
advisory and a job can unset it and reach every card on the node.

## What is isolated

`sandbox.mode` decides what a job can see. It is `none` by default — an upgrade must not
silently change what already-running workloads can reach — so this is opt-in.

| Mode | Namespaces | Filesystem the job sees |
|---|---|---|
| `none` | none | everything the service account can reach |
| `private` | mount, PID, IPC, UTS | the host's, but with its own `/tmp` and `/dev/shm`, and with the account's home, `/etc/tasch`, `/var/lib/tasch` and `/sys/fs/cgroup` masked |
| `strict` | mount, PID, IPC, UTS (+ network if `sandbox.network: none`) | only `sandbox.readonly_paths` (read-only; by default the system directories and the few `/etc` files a shell, DNS and TLS need), `sandbox.writable_paths`, a minimal `/dev`, a private `/proc`, and its own writable `/workspace` |

Both modes run the job as PID 1's child in a fresh PID namespace, so it cannot see or signal
another job's processes, and when the job's supervisor exits the kernel destroys the namespace —
nothing it backgrounded survives. Both set `no_new_privs`, so a setuid binary or a file
capability cannot be used to gain privilege. Both start the job without any capabilities, so it
cannot unmount what is hidden from it. Both mask `/sys/fs/cgroup`, because a job's own
cgroup is owned by the account it runs as and a writable cgroupfs would let a job raise the very
memory limit the scheduler set for it.

No root is required. On an unprivileged worker the sandbox is built inside a user namespace,
with the service account's uid mapped to 0 there — so a job sees itself as root, while outside
the namespace it holds exactly the privileges the service account always had. Jobs report
`uid=0(root)`; that is the mapping, not a privilege.

If isolation is configured and cannot be set up, the job is **failed, not run**. A cluster told
to sandbox its work must not quietly stop doing so.

In every mode, including `none`, a job's environment holds only a short list of harmless variables
from the worker (`PATH`, `HOME`, locale and the like), those named in `pass_env`, and its own. The
worker's `TASCH_*` variables, which can include its token, are never passed on.

### What this does not give you

- **One uid for every job.** All jobs still run as the same service account outside the
  namespace. Two jobs cannot reach each other through the filesystem in `strict` mode, but any
  path listed in `writable_paths` is shared by all of them, and nothing stops a job writing
  where another will read.
- **No syscall filter.** There is no seccomp profile, so the whole kernel API is reachable and a
  kernel vulnerability is a full escape. This is the main reason the isolation is comparable to
  a plain container rather than to a VM.
- **No GPU isolation.** Device nodes are exposed whole to a job the master pinned devices to;
  `CUDA_VISIBLE_DEVICES` remains advisory.
- **`network: host` by default.** A job can reach the cluster's own gRPC and gossip ports.
  `sandbox.network: none` removes that, at the cost of breaking anything that fetches packages
  or datasets, and any multi-node distributed job.

## Deploying safely today

Tasch is safe only on a **trusted network where everyone who can authenticate is already
permitted to run arbitrary code on the cluster** — a private lab cluster, a single-tenant VPC
subnet, or a lab VLAN.

Turn on `auth.enabled`, `gossip.encryption_key`, and `tls.enabled`. `tasch config validate`
reports which of these are missing.

- Firewall ports 50051, 7946, 9090 and, with several masters, 8300 to known cluster hosts only. Never expose them
  to a shared network, a VPN with untrusted peers, or the internet.
- Set `sandbox.mode`. `private` is the cheapest setting that stops jobs reading each other's
  files and Tasch's own credentials; `strict` is what to use if the submitters do not fully
  trust each other. Even then they share one service account and an unfiltered kernel, so do not
  treat a strict sandbox as a boundary against a determined attacker.
- Prefer not to pass long-lived credentials via `--env`. If you must, scope them tightly and
  rotate them, and assume every node has seen them.
- `tls.enabled` covers gRPC, and the HTTP API if `api.tls` is also set; gossip has its own key.
  Setting `tls.ca_file` on the master makes it require client certificates. Workers can present
  one. The `tasch` CLI cannot yet, so it can use a TLS master only if that master does not require
  them.

## Planned

Authentication, mutual TLS, gossip encryption, removal of the plaintext dispatch broadcast, and
worker-side resource enforcement all landed in v0.9.0.

Per-job filesystem, PID, IPC and optional network isolation landed in v0.9.0 as `sandbox.mode`.

What remains before Tasch can claim to be safe for mutually distrusting users: a seccomp profile
bounding the syscalls a job can make, and running jobs as the submitting user rather than as one
shared service account. Until then, the guidance above is the security model.

## Reporting a vulnerability

Open a GitHub issue for anything that is not itself sensitive. For a finding that would put
existing deployments at risk, contact the maintainers privately rather than filing publicly.

Findings already known and documented above — in particular the absence of a seccomp profile and
of a per-job uid — do not need to be reported; they are tracked. A way to escape a `strict`
sandbox that does *not* rely on either of those is a genuine finding, and is worth reporting
privately.
