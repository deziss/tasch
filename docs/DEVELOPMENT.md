# Development Guide

## Build

```bash
make build         # → bin/tasch (native platform)
make build-all     # compile-check all six GOOS/GOARCH targets, no artifacts
make test          # unit tests
make test-windows  # compile-check the Windows tree (incl. its tests) from Linux/macOS
make deb           # → build .deb package
make rpm           # → build .rpm package
make package       # → build both, for amd64 and arm64 (needs nfpm)
make clean         # remove binary and dist/
make proto         # regenerate gRPC stubs
make run-test      # build + integration test (13 scenarios)
```

### On Windows

```powershell
go build -o bin\tasch.exe .\cmd\tasch   # a native build needs no script
.\build.ps1                             # full cross-compile + checksums
.\build.ps1 -Only windows/amd64
.\build.ps1 -SkipTests
```

`build.ps1` uses the same flags as `build.sh` and the Makefile, so an artifact built on Windows
matches one built on Linux. Prefer it to `build.sh`, which needs a POSIX shell.

### Cross-Platform Build

```bash
chmod +x build.sh && ./build.sh
```

Outputs to `dist/bin/`:

| Binary | OS | Arch |
|--------|----|------|
| `tasch-linux-amd64` | Linux | x86-64 |
| `tasch-linux-arm64` | Linux | ARM64 |
| `tasch-windows-amd64.exe` | Windows | x86-64 |
| `tasch-windows-arm64.exe` | Windows | ARM64 |
| `tasch-darwin-amd64` | macOS | Intel |
| `tasch-darwin-arm64` | macOS | Apple Silicon |

Builds use `-trimpath -ldflags="-s -w"` to strip debug symbols and build paths. 32-bit targets are not
supported.

### Why the whole matrix is compiled on every change

Platform-specific code lives behind build tags, so a change to `exec_windows.go` or
`service_windows.go` compiles fine on a Linux laptop and breaks only in the Windows binary. `go build
./...`, `go vet ./...` and `go test ./...` all share that blind spot. CI compiles all six targets and
runs the real test suite on a Windows runner; locally, `make build-all` and `make test-windows` cover
the compile half of that.

Tests that genuinely need Windows (Job Objects, the SCM, DPAPI) can only *run* on Windows. On Linux
they are excluded by build tag, not skipped, so `make test-windows` says plainly that it only checked
they compile.

## Releasing

Rehearse first: **Actions → Release → Run workflow** on the branch to be released (or
`gh workflow run release.yml --ref <branch>`). It builds, packages, signs with a throwaway key
against a registry on the runner, and verifies; it creates no release, tag or public signature,
and pushes nothing. The result is the run's `rehearsal` artifact.

To release, set `VERSION`, add its CHANGELOG section, and push the tag `v<VERSION>`.
[VERIFYING.md](VERIFYING.md) is how the result is checked.

## Project Structure

```
cmd/tasch/main.go              # Single binary, Cobra root, drain logic
internal/
  config/config.go             # Config YAML + TLS + env overrides
  setup/setup.go               # Interactive wizard
  store/store.go               # BoltDB persistence (jobs, groups, fairshare, dead letters)
  daemon/
    master.go                  # Scheduler, gRPC handlers, circuit breaker, multi-resource tracker,
                               # retry, dispatch handshake, walltime enforcer
    worker.go                  # Executor, dispatch stream reconnect, gRPC keepalive, start acknowledgement
    exec_unix.go               # Unix sh -c command builder  (//go:build !windows)
    exec_windows.go            # Windows cmd.exe + Job Object confinement (//go:build windows)
    service.go                 # Shared service lifecycle: ServiceNode, drain, ServiceOptions
    service_windows.go         # SCM handler + install (//go:build windows)
    service_linux.go           # Installs the shipped systemd unit (//go:build linux)
    service_other.go           # Unsupported-platform stubs
    scm_windows.go             # Least-privilege SCM access, so `service status` works unelevated
    metrics.go                 # 10 Prometheus metrics
    stop.go                    # PID stop + SIGKILL fallback
  cli/
    jobs.go                    # tasch jobs * subcommands + dead letter queue
    nodes.go                   # tasch nodes, --groupby os|arch|platform|...
    placement.go               # --os/--arch/--platform composed into the CEL requirement
    connect.go                 # gRPC client from config
  onboard/                     # tasch doctor / tasch firewall
    probes.go                  # DNS, TCP, UDP, TLS probes; hints name the machine and the command
    time_*.go                  # Time-sync check: w32tm / timedatectl / systemsetup
    firewall_*.go              # Scoped rule planning + apply, per platform
  secret/                      # Where a node's access token lives, outside config.yaml
    secret.go                  # Refs, store/resolve/delete
    protect_windows.go         # DPAPI, current user (//go:build windows)
    protect_other.go           # 0600 file; no OS facility available (//go:build !windows)
  config/
    config.go                  # Config YAML + TLS + env overrides + secret-ref resolution
    statedir*.go               # %ProgramData%\tasch | /var/lib/tasch | ~/.tasch
  logging/rotate.go            # Size-bounded log rotation
pkg/
  profiler/
    profiler.go                # Shared ClassAd struct + profiling + gossip size fitting
    profiler_linux.go          # NVIDIA + AMD + Jetson (//go:build linux)
    profiler_windows.go        # WMI/PowerShell + NVIDIA fallback (//go:build windows)
    profiler_darwin.go         # Apple Metal + Unified Memory (//go:build darwin)
    profiler_fallback.go       # Empty stub for other OS (//go:build !linux && !windows && !darwin)
  scheduler/queue.go           # Min-heap, Job/JobGroup, OnJobChange/OnGroupChange hooks, fairshare
  matchmaker/evaluator.go      # CEL evaluation
  discovery/discovery.go       # Memberlist + EventHooks (OnJoin, OnLeave)
```

## Tests

**Unit tests** (13): `make test`
- `pkg/matchmaker`: 5 tests (CEL expressions)
- `pkg/scheduler`: 8 tests (queue, FIFO, state, cancel, backfill, fairshare, queue limit, persistence hooks)

**Integration** (13 scenarios): `make run-test`

| # | Scenario |
|---|----------|
| 1 | Cluster topology — both nodes visible |
| 2 | Basic job submit + COMPLETED assertion |
| 3 | Priority + walltime job |
| 4 | List all jobs |
| 5 | Job detail (`jobs status`) |
| 6 | Submit + Cancel → CANCELLED assertion |
| 7 | Stream logs from completed job |
| 8 | Distributed training (`jobs train`) + group listing |
| 9 | Env var injection + output verification |
| 10 | `tasch nodes` from worker config |
| 11 | `tasch jobs` from worker config |
| 12 | Multi-resource constraint (CPU + Memory) → COMPLETED |
| 13 | Over-subscription → stays QUEUED → cancel |

## Code Patterns

### Adding a new GPU vendor

1. Detect in the appropriate platform profiler file (`profiler_linux.go`, `profiler_windows.go`, `profiler_darwin.go`)
2. Set `gpu_vendor` string in the `Host` struct (e.g. `"intel"`)
3. Add env var injection branch in `dispatchJob()` in `master.go`
4. Add CEL example to `docs/USER_GUIDE.md`

### Adding a new ClassAd field

1. Add detection to `pkg/profiler/profiler.go` (or the appropriate OS file)
2. Add field to the JSON ClassAd map in `profiler.go`
3. Add to the CEL variable table in `docs/USER_GUIDE.md` and `README.md`

### Adding persistence for a new data type

1. Add bucket + methods to `internal/store/store.go`
2. Wire hook in `StartMaster()` in `internal/daemon/master.go`

### Adding a Prometheus metric

1. Define in `internal/daemon/metrics.go`
2. Register in `initMetrics()`
3. Increment/observe in master.go handlers

### Adding a circuit breaker rule

Modify the `shouldCountAsFailure()` function in `master.go`. Currently excludes: cancelled jobs, walltime kills, and duplicate poison-pill job IDs.

### Adding a new platform build target

1. Update `GOOS`/`GOARCH` combinations in **both** `build.sh` and `build.ps1` (and `Makefile`'s
   `build-all`), then the matrix in `.github/workflows/ci.yml`
2. Add a platform profiler file if needed with the appropriate `//go:build` tag
3. Add `exec_<platform>.go` if command execution differs

## Dependencies

| Package | Purpose |
|---------|---------|
| `go.etcd.io/bbolt` | BoltDB embedded database |
| `prometheus/client_golang` | Metrics |
| `hashicorp/memberlist` | SWIM gossip |
| `google/cel-go` | CEL expressions |
| `shirou/gopsutil/v3` | CPU/memory profiling |
| `spf13/cobra` | CLI framework |
| `gopkg.in/yaml.v3` | Config file |

All pure Go — no CGo. Produces static binaries suitable for containerization and bare-metal deployment.
