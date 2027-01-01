# Changelog

## [Unreleased]

## [v0.11.2] — 2027-01-02

Jobs that Tasch has confirmed are no longer lost when the master crashes or its disk fills up, and the
known ways around its own protections are closed. Read "Changed" before upgrading. There is no separate
v0.11.1 release: this version includes it.

### Changed — may need action

- **Submitting, cancelling and reporting results wait for the disk.** They can now fail with
  "could not be confirmed as saved", which means the outcome is unknown. The message names the job, so
  check it before submitting again.
- **A master that cannot save stops taking work.** It refuses submissions, dispatches nothing and
  returns 503 from `/ready` until saving works again. A save that takes over 5 seconds counts as
  failing.
- **A failed job with retries left is shown as `QUEUED`**, not `FAILED`, until its retry. Its status
  includes the last error and when it will run.
- **A master whose database cannot be read refuses to start** instead of starting empty. A single
  damaged record is still skipped and logged.
- **A job is stopped on its worker in more cases**: when the worker drops out of the cluster but is in
  fact still running it, when a start was never acknowledged, and when a worker reconnects with a job
  that was cancelled or given to another one meanwhile. Such jobs used to go on running unnoticed.
- **Upgrade all masters of a multi-master cluster together.** Older ones do not know the new retry
  command.
- **Unknown configuration keys stop the start.** A config that failed to load used to be replaced by
  the defaults, which have authentication off. Run `tasch config validate` first.
- **Jobs no longer inherit the worker's environment**, which could include its token. They get `PATH`,
  `HOME`, locale and similar; list anything else, such as proxy settings, in the new `pass_env`.
- **Workers need a token with the `worker` or `admin` role.** A `user` token is refused.
- **`strict` sandboxes see only selected files in `/etc`**, not the whole directory. List others in
  `sandbox.readonly_paths`.
- **Distributed jobs are subject to accounts, partitions and quotas**, like all other jobs. Every rank
  and every array task counts against `max_queued_jobs`.
- **`api.tls` without `tls.enabled` is an error.** It used to serve plaintext.
- **`workspace.host_address` must be an IP address**, and IDE ports are published only there.
- **Sandboxed jobs hold no capabilities**, although they still appear as uid 0. This matters mainly
  on workers that run as root: such a job can no longer override file permissions.
- **Draining stops queued jobs from starting.** They run after the restart.

### Security

- The HTTP API's log stream requires a login, and every RPC now has an explicit list of roles. Any
  user's token could previously receive other teams' jobs and secrets, or report false results.
- Requests without an identity get no access; they were treated as an administrator.
- Sandboxed jobs cannot read Tasch's config, token or TLS key. They now run without any Linux
  capabilities; they could previously unmount whatever was hidden from them.
- Workspace containers run with fewer privileges and with limits, and keep secrets out of process
  arguments and listings. Requests from other web origins are refused.
- GitHub Actions, build tools and base images are pinned. Releases are built with Go 1.27.5.

### Fixed

- The master confirmed jobs before saving them. Under load, a crash lost up to the last 1,000 confirmed
  jobs, and with a full disk every job.
- Waiting retries were forgotten by a restart and could not be cancelled, and jobs depending on them
  were failed too early.
- After a restart, a job meant to run only if another succeeded also ran if that one had failed.
- Arrays and distributed jobs could be half saved.
- A dispatch could be forgotten by a crash and its attempt number used again for another worker.
- A late worker could take back a job that was already running elsewhere, and a worker leaving the
  cluster could fail a job that was waiting for its retry, which could block the queue.
- Lowering `max_queue_size` dropped saved jobs at the next start.
- A job could still start after its cancel was confirmed, if the cancel came while it was being
  dispatched.
- After the master had been away for about a minute, workers never found it again and had to be
  restarted. They now return by themselves, and at once after a short restart.
- A distributed job that lost a rank before it started, or was interrupted by a restart, could leave
  other ranks queued for ever.
- A master crash during a preemption could end the preempted job instead of delaying it.
- When a job was retried on a worker where its previous attempt was still ending, that attempt's
  cleanup deleted the new one's working directory and made it impossible to cancel.
- Of several cordons or reservations made at the same moment, some could be forgotten by a restart.
- On Windows, a job's CPU limit was 100 times too low, which made jobs extremely slow.
- After a master restart, a worker could take a minute or more to become usable again if another worker
  told it about the restart first.
- The list of cluster members could be read while it was being changed.
- With several masters, one could fail its very first start if the others had already elected a leader.
- A negative GPU count crashed the master. Invalid resources are now refused, and a panic in one
  request no longer ends the process.
- The packaged systemd unit prevented resource limits from being applied and made every sandboxed job
  fail. If you copied the unit to `/etc/systemd/system`, or used `tasch service install`, replace it.
- Idle workers were disconnected every few minutes with `too_many_pings`.
- `tasch jobs logs` left open blocked the master's shutdown, and a stalled viewer could block
  scheduling. Lines written while the backlog was being sent are no longer lost.
- A gang whose ranks did not all fit in the queue left some of them there for ever. Gangs no longer
  start on cordoned nodes, are refused at submit if their account could never run them, and survive
  a master restart while they wait.
- The sandbox tests had been skipping themselves everywhere, and the end-to-end suite had been
  failing unnoticed. CI now runs both.

### Added

- `--partition` and `--account` for `tasch jobs train`.
- Limits on request size, open streams and shutdown time.

### Known limits

- Running several masters, and workspaces, are experimental. See `docs/SETUP.md` and
  `docs/WORKSPACE_LIFECYCLE.md`.

## [v0.11.0] — 2026-12-30

### Added

- **MCP endpoint at `POST /mcp`** on the HTTP API, for agent hosts that use an API key as the bearer
  token. Streamable HTTP, stateless, built on the official Go SDK. Off unless `api.enabled`,
  `api.mcp: true` and `auth.enabled` are all set. Each tool checks the caller under the RPC it stands
  for, so policy, job ownership and the worker-role refusal are the gRPC ones. Read tools:
  `cluster_status`, `list_nodes`, `list_jobs`, `get_job`, `tail_job_logs` (capped, marked untrusted),
  `list_reservations`. `cancel_job` is listed only with `api.mcp_writes: true`. There is no submit tool.
  Recognisable passwords and tokens are hidden in job commands and log lines.

### Security

- Releases are built with Go 1.26.12, which fixes standard-library vulnerabilities in 1.26.11.

## [v0.10.0] — 2026-12-01

Mostly Windows and cross-OS work. A Windows node used to run only as a foreground process with
plaintext credentials, no inbound firewall rules, and no way to tell why it had not joined. It is now
a first-class member of a mixed fleet.

### Added

- **Windows service.** `tasch service install|start|stop|status|uninstall` registers the node with
  the service control manager: delayed auto-start, recovery actions on crash, and a preshutdown
  timeout derived from `drain_timeout` so a reboot drains instead of killing jobs at 30 seconds.
  Handles Stop, Shutdown *and* PreShutdown. `status` opens the SCM with least privilege, so it works
  from an unelevated prompt; the mutating verbs say plainly that they need elevation instead of
  failing with a bare "Access is denied".
- **Job Object confinement.** Jobs run inside a Windows job object with memory and process-count
  ceilings and `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`, so a cancelled job's whole process tree dies
  including grandchildren that detached. Child processes are created suspended, assigned to the
  object, then resumed, because a process can escape a job object in the window between being born
  and being assigned. There is no OOM killer on Windows, and the worker now says so at startup
  instead of leaving an operator to compare behaviour across a mixed cluster and guess.
- **`tasch doctor`** checks DNS, the master's gRPC port, gossip UDP, TLS and time synchronisation in
  that order, exits non-zero with a distinct code per cause, and names the machine to fix — which
  in a cross-OS cluster is usually the master, not the node reporting the problem. `--json` for
  deployment scripts.
- **`tasch firewall show|open|close|list`** plans and applies inbound rules scoped to the cluster's
  subnet. Unscoped rules are refused without `--allow-any`, and the Public profile is never touched.
  Windows uses `New-NetFirewallRule`; Linux emits `firewall-cmd` rich rules; raw nftables/iptables
  hosts get the equivalent commands printed rather than have their rule sets edited underneath them.
- **`tasch token set|status|clear`.** The access token no longer has to live in `config.yaml`. It
  moves to the state directory, protected by DPAPI on Windows, and the config keeps only a
  reference. The setup wizard now reads the token without echoing it — it previously printed every
  character to the console, and into any recording of the install.
- **Placement by OS and architecture.** `tasch jobs submit --os windows --arch amd64`, or
  `--platform windows/amd64`, alongside the existing CEL. New node attributes: `ad.platform`,
  `ad.os_family`, `ad.os_product`, `ad.os_build`, `ad.os_is_server`. `tasch nodes --groupby os`
  (or `arch`, `platform`, `os_family`, `os_product`, `os_is_server`) summarises the fleet.
- **Unsatisfiable requirements are rejected at submit time** with what the cluster actually has:
  `ad.os == "freebsd"` used to compile, submit, and then sit in the queue forever while the operator
  waited for a node that would never appear.
- **Per-OS state and log paths**: `%ProgramData%\tasch` for a service, `~/.tasch` otherwise, overridable
  with `TASCH_DATA_DIR`; size-bounded log rotation.
- **`build.ps1`** cross-compiles with the same flags as `build.sh`, and CI gained a Windows job that
  runs the real test suite — the Job Object, exec and DPAPI tests had never run in CI before.

- **Docker.** A `Dockerfile` (multi-stage, `make build`'s own flags reused so the image and the
  bare-metal binary cannot drift) and `configs/config.docker.yaml`, a container-oriented default
  with the HTTP API enabled. Composed with Aerie's own Docker support via `aerie/docker-compose.yml`.
  Per-job `--cpus`/`--memory` enforcement still needs the systemd unit — a plain container has
  no cgroup delegation to give a job's children — see the Dockerfile's own note and SECURITY.md.
  Releases publish the image to `ghcr.io/deziss/tasch` for linux/amd64 and linux/arm64, tagged
  `latest`, `vX.Y.Z` and `X.Y`, plus a `docker load`-able `tasch-vX.Y.Z-docker-linux-amd64.tar`
  release asset for hosts that cannot reach the registry. CI builds the image on every push so a
  broken Dockerfile is caught before a release rather than during one.

### Changed

- **Go 1.26 is now required.** `google.golang.org/grpc` v1.85.0, `golang.org/x/net` and
  `prometheus/common` all declare `go 1.26.0`, so the module cannot be built by an older
  toolchain. CI installs the newest patch release of that minor rather than a fixed older one,
  which is how the previous pin drifted behind `go.mod` without anything noticing.
- Dependencies updated: gRPC v1.85.0, cel-go v0.31.0, gopsutil v3.24.5, memberlist v0.7.0,
  bbolt v1.5.0, `x/sys` v0.50.0, protobuf v1.36.12, cobra v1.10.2,
  `prometheus/client_golang` v1.25.0, connect v1.21.1. `x/term` became a direct dependency for
  the non-echoing token prompt.

### Fixed

- **`tasch stop` refused to stop a renamed binary.** The safety check that stops the PID file's
  process from signalling something unrelated compared the image name against exactly `tasch` /
  `tasch.exe`. `build.ps1` and `build.sh` ship `tasch-windows-amd64.exe` and friends, and packagers
  rename the binary, so `tasch stop` on a healthy node reported a "stale pid file", deleted it, and
  stranded the process running. The name now matches `tasch` or `tasch` with a `-`/`_` suffix (any
  extension), which still rejects an unrelated process that reused the PID.
- **Linux CI could not run the test suite.** Two tests failed on every GitHub ubuntu runner:
  the sandbox tests treated a refused `mount --make-rprivate` as a broken sandbox instead of an
  unsupported host (the skip probe checked namespace creation, which the runners allow, but not
  the remount, which they deny), and the log-rotation test asserted a file mode that contradicted
  the 0640 it creates. The sandbox tests now probe the real first mount step and skip when the
  host refuses it; the rotation assertion checks the world bits, which is what it always meant.

## [v0.9.0] — 2026-09-08

Correctness, security, and release-engineering release. Four crash- or wedge-class defects are
fixed, the API is no longer open to anonymous callers, and the project now has CI.

**Licence change:** Tasch is now under the **GNU Affero General Public License v3.0**
(previously MIT). Running a modified version as a network service obliges you to offer its
source to the users of that service.

### Fixed — crashes and stalls

- **8-GPU nodes could not join a cluster.** The gossip delegate ignored memberlist's 512-byte
  metadata limit, and memberlist panics rather than erroring above it. A realistic 8×A100
  ClassAd serialises to 553 bytes, so the worker panicked at startup on exactly the hardware
  Tasch targets. The ClassAd is now fitted to the limit, preserving every field reachable from
  a CEL requirement.
- **The master died with an unrecoverable fatal error.** The 60-second fairshare persistence
  tick marshalled the live usage map without holding its lock while job completions wrote to
  it, producing `concurrent map read and map write` — which `recover()` cannot catch.
- **The scheduler wedged whenever a gang rank reached the head of the queue.** An early
  `continue` meant to skip the direct-match phase skipped backfill too, so no single job
  dispatched anywhere in the cluster — permanently, if a restart had orphaned the rank.
- **Every GPU job was pinned to device 0.** Device indices were computed as `0..N-1` without
  consulting what was already allocated, so concurrent jobs collided on one card while the
  rest of the node idled.

### Fixed — correctness

- Resource release is idempotent and keyed by job ID; the six paths that can end a job can no
  longer compound into a node reporting more free GPUs than it has.
- A reconciliation loop rebuilds resource accounting from the live job set every 60 seconds,
  so drift from a restart or a missed release is corrected rather than permanent.
- Matching and dequeuing are now atomic, closing a window where a job was dispatched to a node
  that had been matched against a different job.
- Dispatches carry a fencing token; results from a superseded attempt are discarded instead of
  releasing the current node's resources.
- Cancelled and walltime-killed jobs are no longer retried.
- `Requeue` refuses a job already in the heap, which used to corrupt the heap index and
  silently evict an unrelated job.
- A cancel landing between dequeue and dispatch is no longer overwritten by `MarkRunning`.
- Job IDs are 64-bit, and a duplicate is rejected rather than overwriting another job.
- Resource reservations can be stated explicitly (`--cpus`, `--memory`) instead of being
  scraped out of the CEL requirement with a regex that most expressions did not match.
- Walltime and cancel kill the whole process group, so backgrounded grandchildren no longer
  survive and hold their GPUs.
- CEL requirements are validated at submit time instead of failing to match forever in silence.
- In-memory job records, log buffers, and the CEL program cache are all bounded.
- A stale PID file no longer permanently prevents startup; `tasch stop` waits for the
  configured drain instead of a hardcoded 15 seconds.
- The dispatch handshake no longer depends on the worker guessing the master's metrics port.

### Added — high availability

- **Optional multi-master operation with automatic failover.** The master was a single point of
  failure: one process held the queue, one BoltDB file held the state, and workers dialled one
  address. Losing that host meant no dispatch, no submission, no status and no results until
  someone restarted it, and anything not yet flushed to disk was gone.
- Scheduler state is replicated across masters through Raft. Losing the leader elects a new one
  that already holds the queue, the running jobs, the groups, the fairshare accounting and the
  cordons.
- The leader makes scheduling decisions locally and replicates the *decision*. Matching involves
  CEL evaluation against live cluster membership, which is neither deterministic across replicas
  nor expressible in a log entry; replicating "this job goes to that node" as a fact keeps every
  replica identical without it.
- Followers serve reads and redirect writes, naming the leader, so a failover looks like a brief
  retry rather than a lost submission.
- Clients and workers find the leader automatically and re-resolve it on every reconnect —
  dispatch streams, start acknowledgements and result reports all follow it.
- Masters now share one gossip cluster via `gossip.join`. Without it each forms its own
  membership view and a leader can only dispatch to the workers that happened to join it.
- Off by default, and off is exactly the previous single-master behaviour: no quorum requirement,
  no replication, no new failure modes.
- Enabling it requires an odd number of masters, three at minimum. Raft commits nothing without a
  majority, so quorum is `floor(N/2)+1` and the failures survived are `N-quorum`. Two masters
  have a quorum of two: losing either leaves the survivor holding a complete copy of the state
  but unable to elect a leader or commit anything. That is the same zero failures a single
  master tolerates, with twice the hardware that can fail and a far harder recovery — so the
  configuration is rejected rather than allowed to look like an improvement. Even sizes are
  rejected for the same arithmetic: four survive one failure, exactly like three.

### Changed — master restart

- **A master restart no longer destroys running work.** Every RUNNING job was marked FAILED
  without contacting anyone, while the workers carried on executing them. The new master's empty
  resource accounting therefore believed those nodes were idle and immediately oversubscribed
  them, and when a job eventually finished its result was discarded because the master no longer
  had a record of it.
- Workers now report their in-flight jobs whenever they establish a dispatch stream, and the
  master adopts them — restoring them to RUNNING on that node, keeping the dispatch attempt so
  the result is not later mistaken for a stale one, and re-booking their resources.
- A job that no worker claims within 90 seconds is failed. The test is adoption rather than
  connectivity: a worker that reconnects without claiming a job is stating it is not running it,
  and treating a reachable node as proof of life left such jobs RUNNING forever.
- A worker reporting a job the master has since cancelled is told to stop it, rather than the
  orphan being left to occupy the node.
- This depends on the worker outliving the master, so it applies to separate processes; in
  `role: both`, killing the process takes the worker with it.

### Fixed — hardware detection

- **Windows reported 0 MB of VRAM for every modern GPU.** `Win32_VideoController.AdapterRAM` is
  a 32-bit field, so a card with 4 GB or more wraps — PowerShell renders it negative — and the
  code clamped anything negative to zero. No `ad.gpu_memory_mb` requirement could match on
  Windows at all. The driver's own 64-bit size is now read from the registry, with the wrapped
  value reinterpreted as unsigned when the registry has no entry.
- **macOS advertised a GPU that was not there.** The count was set to 1 whenever
  `system_profiler` merely succeeded, so a headless Mac or a VM attracted GPU jobs it could not
  run. Only adapters actually reported are counted now.
- **macOS kept only the last GPU it saw**, so a machine with a discrete card plus integrated
  graphics, or an eGPU, reported one instead of two — and could attribute one adapter's VRAM to
  another.
- **macOS invented a VRAM figure.** When system memory could not be read it fell back to a
  hardcoded 8 GB, which would let a job match a machine that could not hold it. It now reports
  nothing rather than a guess.
- **GPU probes can no longer hang startup.** All twelve vendor-tool invocations used plain
  `exec.Command` with no deadline. An `nvidia-smi` stuck in uninterruptible sleep — the routine
  outcome when a GPU falls off the bus, which is exactly when you want the node to still report
  in — blocked ClassAd generation indefinitely, so `StartWorker` never returned and `tasch start`
  hung with no message and no watchdog. Every probe now has a 10-second budget and the hung
  process is killed rather than left behind.

### Changed — fairshare

Fairshare was advertised as a feature but barely functioned. Three defects, all fixed:

- **Usage is now resource-weighted.** It was raw wall-clock seconds, so a job holding 64 GPUs
  accrued exactly as much as one running `sleep`. A user could saturate every accelerator in the
  cluster and be billed like an idle one. A GPU-second now costs 32 CPU-seconds by default, with
  the weights configurable.
- **The penalty tracks a user's share of recent usage**, not an absolute number of seconds. An
  absolute figure produced no useful penalty on a small cluster and an overwhelming one on a
  large busy cluster; a share means the same thing on both.
- **Queued jobs are reprioritised.** The penalty was applied once at submission and frozen into
  the job, so a user who filled the queue and only then became the heaviest consumer kept their
  entire backlog at its original priority — precisely the case fairshare exists to handle.
- The decay half-life is configurable and defaults to 24 hours. It was a hardcoded factor giving
  a half-life of roughly thirteen minutes, short enough that a user could saturate the cluster
  all morning and carry no penalty by lunchtime.
- Accounts that decay to nothing are dropped, so a cluster that has seen many one-off users does
  not accumulate entries forever.

### Added — API

- **`ListJobs` is paginated.** It previously returned every job in one message: an unbounded
  allocation on the master, and on a busy cluster a response large enough to exceed gRPC's
  receive limit and fail the call outright rather than return a large result. The CLI follows
  pages transparently, and `tasch jobs --limit` bounds what it prints, reporting what it omitted.

### Added — node maintenance

- **`tasch nodes cordon`, `uncordon` and `drain`.** There was no way to take a node out of
  service: an operator's only options were to kill the worker, failing every job on it, or to
  wait. Cordoning stops new dispatches and lets running jobs finish; draining also cancels them.
- Cordons are persisted, because a node taken out of service for maintenance that silently
  returns to rotation after a master restart is worse than never having cordoned it.
- `tasch nodes` now reports each node's scheduling state — ready, cordoned with a reason, or
  circuit-broken — plus its running jobs and GPU usage, so a full queue against an idle cluster
  can be diagnosed without reading the master's logs.
- Cordoning requires an admin principal, since it affects everyone's work.

### Added — resource enforcement

- **Job reservations are now real limits on Linux.** `--cpus` and `--memory` are applied as
  cgroup v2 `cpu.max` and `memory.max`, and every job gets a process cap whether or not it
  reserved anything. Previously the master's resource tracking was pure bookkeeping: it decided
  where a job fit and nothing on the worker enforced that decision, so a job reserving one core
  could consume the whole machine and a fork bomb could take a worker down with every job on it.
- Exceeding a memory reservation reports "out of memory: exceeded the N MB reservation" instead
  of an opaque "signal: killed", and peak memory is logged on completion.
- The child is placed into its cgroup at clone time, so there is no window in which it runs
  unconfined.
- Enforcement is best-effort: a worker that cannot obtain a delegated cgroup warns at startup
  and runs jobs without limits, rather than refusing to work. The packaged systemd unit sets
  `Delegate=cpu memory pids`, which is required for any of this to engage.
- This confines resource usage; it is not isolation. Jobs still share the service account's
  filesystem and network, and GPUs remain advisory since cgroup v2 has no GPU controller.

### Added — security

- **Token authentication** with `user`, `admin`, and `worker` roles. Job ownership is enforced
  on cancel, status, and logs, and listings are scoped to the caller. Identity comes from the
  verified principal, so `--user` can no longer be used to evade a fairshare penalty or
  impersonate another user. Off by default; see `SECURITY.md`.
- **Mutual TLS** — setting `tls.ca_file` on the master now genuinely requires and verifies
  client certificates. Previously the documentation claimed mTLS while the master never asked
  for a certificate.
- **Gossip encryption** via `gossip.encryption_key`, closing open cluster membership.
- **Per-node dispatch.** The ZeroMQ PUB/SUB bus is gone. It broadcast every job's command and
  environment variables in cleartext to every subscriber, with targeting enforced only by the
  receiving worker — anything that could reach port 5555 could harvest every credential the
  cluster dispatched. Dispatch now rides the authenticated gRPC connection, and nothing listens
  on 5555.
- The dispatch acknowledgement is an authenticated RPC rather than an unauthenticated HTTP
  endpoint that could be used to forge acknowledgements for guessed job IDs.
- HTTP timeouts on the metrics server, a configurable `metrics_bind`, worker-side concurrency
  and output caps, and a hardened systemd unit.

### Added — operations

- **CI**: build matrix across all six targets, `gofmt`, `go vet`, staticcheck, golangci-lint,
  race-enabled tests with a coverage floor, `govulncheck`, and dependabot.
- **Release workflow** producing checksums, cosign signatures, and an SBOM.
- `tasch version` and `tasch config validate`, with warnings for insecure settings.
- Structured JSON logging with a `job_id` field correlating master and worker.
- Thirteen new metrics, including queue-wait and scheduling-loop histograms, per-state job
  gauges, and GPU utilisation. Worker-only nodes now serve `/metrics`, `/health`, and `/ready`.
- `/health` reflects the scheduling loop instead of returning a constant 200.
- BoltDB schema versioning with a migration path; unreadable records are reported rather than
  silently skipped.
- Config validation at startup: role, ports, TLS files, and auth principals.

### Changed

- Go 1.25 is now required — `google.golang.org/grpc` v1.82.1 is the first release without
  GO-2026-6061, a vulnerability in the HTTP/2 server the master runs.
- `ports.zmq` is unused and nothing binds it.
- Documentation now matches the implementation; several claims that did not (mTLS,
  Intel-on-Linux GPU detection, "always 200" health, output paths) have been corrected.

## [v0.8.0] — 2026-06-26

Cross-platform multi-GPU support, OS-aware GPU binding, platform-agnostic worker execution, and enhanced test coverage.

### Added
- **Cross-platform GPU detection** — Platform-specific profiler files via Go build tags:
  - `profiler_linux.go`: NVIDIA (`nvidia-smi`), AMD (`rocm-smi`), Jetson Tegra (sysfs)
  - `profiler_windows.go`: WMI/PowerShell `Win32_VideoController` (NVIDIA, AMD, Intel, Qualcomm Adreno) + `nvidia-smi.exe` fallback
  - `profiler_darwin.go`: Apple Metal models + Unified Memory from `sysctl hw.memsize` + `system_profiler SPDisplaysDataType`
  - `profiler_fallback.go`: Compilation stub for unsupported OS (FreeBSD, etc.)
- **OS-aware GPU env binding** — Master injects the correct env var per GPU vendor on dispatch:
  - NVIDIA: `CUDA_VISIBLE_DEVICES`
  - AMD: `HIP_VISIBLE_DEVICES`
  - Intel: `ONEAPI_DEVICE_SELECTOR` + `SYCL_DEVICE_FILTER`
  - Apple: `METAL_DEVICE_INDEX`
- **Platform-agnostic worker command execution** — `exec_unix.go` (sh -c) and `exec_windows.go` (cmd.exe /d /c, hidden console window)
- **Cross-compilation build script** — `build.sh` targets 6 platforms: `linux/amd64`, `linux/arm64`, `windows/amd64`, `windows/arm64`, `darwin/amd64`, `darwin/arm64` (32-bit excluded). Strips debug symbols with `-ldflags="-s -w"`.
- **CEL ad.gpu_vendor** extended to include `intel` and `apple` values
- **Integration test improvements** — `test.sh` updated to 13 scenarios:
  - Explicit `metrics` port in test config (`9092`) to avoid conflicts
  - Cluster topology validation (both nodes must be visible before tests run)
  - `wait_for_job` helper with state-assertion and configurable timeout
  - Test 12: Multi-resource constraint (CPUs + Memory)
  - Test 13: Resource over-subscription stays QUEUED, cancel validation

### Changed
- `profiler.go` refactored — GPU detection delegated to OS-specific files; shared `Host` struct retained
- Worker command builder replaced hardcoded `sh -c` with `prepareCommand()` platform abstraction

---

## [v0.7.0] — 2026-04-10

Debian and RPM packaging, systemd integration, and system-wide configuration.

### Added
- **.deb and .rpm packaging** via `nfpm`. Build with `make deb`, `make rpm`, or `make package`.
- **systemd integration** — `tasch.service` unit file included in packages.
- **System-wide configuration** — Prioritizes `/etc/tasch/config.yaml` and `/var/lib/tasch/` for database/PID when running as a global service.
- **Automated user creation** — `postinstall.sh` creates `tasch` system user/group with isolated home in `/var/lib/tasch`.
- **Makefile targets** — `package`, `deb`, `rpm` added for automated distribution builds.

---

## [v0.6.0] — 2026-04-06

Production robustness: persistence, retry, health checks, circuit breaker, GPU tracking, TLS.

### Added
- **BoltDB persistence** — Jobs, groups, fairshare to `~/.tasch/tasch.db`. Master restart resumes queued jobs.
- **Job retry** — Auto-retry failed jobs (default 3×) with exponential backoff (10s, 40s, 90s).
- **Dead letter queue** — Jobs exhausting all retries archived. `tasch jobs failed` to view.
- **Health endpoints** — `/health` (liveness), `/ready` (readiness with members, queue depth, drain status).
- **Queue size limits** — Max 10,000 jobs (configurable). Rejects with `RESOURCE_EXHAUSTED` when full.
- **Graceful drain** — `tasch stop` → stop accepting → wait for running jobs → shutdown.
- **Double-start prevention** — PID file check on `tasch start`.
- **Stop with grace period** — SIGTERM → 15s wait → SIGKILL fallback.
- **ZMQ auto-reconnection** — Worker reconnects with exponential backoff (1s–30s).
- **gRPC keepalive** — 30s heartbeat, 10s timeout on worker connections.
- **ReportResult retry** — Worker retries result reporting with exponential backoff (up to 30s) indefinitely.
- **Circuit breaker** — 3 consecutive failures on a worker → blocked 5 minutes.
- **GPU resource tracking** — Allocated GPUs tracked per node, prevents oversubscription.
- **Multi-resource tracking** — CPU cores and memory also tracked per node alongside GPUs.
- **ZMQ dispatch handshake** — Worker sends `/acknowledge_start` HTTP POST to master; unacknowledged jobs re-queued after 10s timeout.
- **Async DB writes** — Buffered `dbWriteChan` channel decouples scheduler hot path from BoltDB disk writes.
- **TLS support** — Optional mTLS for gRPC. Config fields: `tls.enabled`, `tls.cert_file`, `tls.key_file`, `tls.ca_file`.
- **Persistence hooks** — `OnJobChange`/`OnGroupChange` callbacks on GlobalScheduler for write-through persistence.
- Config fields: `max_queue_size`, `max_retries`, `drain_timeout`, `tls`, `ports.metrics`.

### Changed
- `Enqueue()` returns `error` (queue full check).
- `StartMaster()` returns `*MasterHandle` with `Draining` flag and `Queue` ref for drain orchestration.
- Scheduler state changes fire persistence hooks (outside lock).
- Circuit breaker now excludes cancelled jobs, walltime kills, and poison-pill duplicates from failure counter.

---

## [v0.5.0] — 2026-04-06

Observability and failure handling.

### Added
- **Prometheus metrics** — 10 metrics: jobs submitted/completed, queue depth, running jobs, cluster nodes, dispatch duration, job duration, groups pending, walltime kills, worker lost.
- **Worker loss detection** — Gossip EventHooks `OnLeave` → fail running jobs on departed worker.
- **Gang scheduling timeout** — 5 min timeout for distributed groups waiting for nodes.
- **`CreatedAt` on JobGroup** — Enables gang timeout tracking.
- **`RunningJobsOnNode()`** — Enables worker loss cleanup.
- **Metrics HTTP server** on configurable port (default 9090).

---

## [v0.4.0] — 2026-04-06

Unified binary, interactive setup, AMD GPU support, CLI redesign.

### Breaking Changes
- Single `tasch` binary replaces `master`, `worker`, `cli`.
- CLI renamed: `tasch submit` → `tasch jobs submit`, `tasch status` → `tasch nodes`, etc.

### Added
- `tasch setup` interactive wizard → `~/.tasch/config.yaml`.
- `tasch start` / `tasch stop` — config-driven daemon.
- AMD GPU detection via `rocm-smi`. `gpu_vendor` ClassAd field. Auto `HIP_VISIBLE_DEVICES`.
- CLI works from any machine (reads master addr from config).

---

## [v0.3.0] — 2026-04-06

GPU-aware scheduling, cross-server clusters, distributed training.

### Added
- NVIDIA GPU detection, `TASCH_MASTER_ADDR` for remote workers, `SubmitDistributedJob` RPC, gang scheduling, group completion tracking, `--gpus`/`--env` flags, `CUDA_VISIBLE_DEVICES` auto-set.

---

## [v0.2.0] — 2026-04-04

Job lifecycle, backfill, fairshare, walltime, log streaming.

---

## [v0.1.0] — Initial Release

Memberlist gossip, ZMQ dispatch, CEL matchmaking, min-heap scheduler.
