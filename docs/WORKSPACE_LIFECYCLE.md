# Workspace Lifecycle

Tasch includes a built-in **workspace provisioning and lifecycle** component (`pkg/workspace`, `internal/daemon/workspace.go`, `tasch workspace`) for interactive container-based environments alongside batch job scheduling.

## Capabilities

1. **Workspace creation** — Provision Docker containers with GPU, CPU, memory, TTL, and idle-timeout settings (`tasch workspace create`).
2. **Docker image selection** — Select from an allowlisted catalog of images by alias or Docker reference (`tasch workspace images`), with optional `allow_custom_images` policy.
3. **Persistent home directories** — Each user receives a dedicated host directory (`<home_base_dir>/<user>`) mounted at `/workspace` and `/home/<user>` inside the container. Normal stop/delete/cleanup operations preserve persistent home data; only `--purge-home` removes it.
4. **JupyterLab lifecycle** — Start, stop, and check JupyterLab (`jupyter lab`) inside a workspace with per-workspace port allocation and random token authentication (`tasch workspace jupyter start|stop|status`).
5. **VS Code lifecycle** — Start, stop, and check browser VS Code (`code-server`) inside a workspace with per-workspace port allocation and generated password authentication (`tasch workspace vscode start|stop|status`).
6. **Workspace cleanup** — Explicit stop/delete plus an automatic background reaper that removes workspaces past their TTL (`ttl_seconds`) or idle timeout (`idle_timeout_seconds`) while preserving persistent home directories (`tasch workspace cleanup`).
7. **Per-user environment configuration** — Manage persistent per-user environment variables (`tasch workspace env set|get|unset`), merged in precedence order:
   `image defaults -> global workspace defaults -> per-user config -> workspace request -> system identity vars`.

## Configuration (`config.yaml`)

```yaml
api:
  enabled: true
  bind: "127.0.0.1:8080"

workspace:
  enabled: true
  docker_binary: "docker"
  home_base_dir: "/var/lib/tasch/workspaces/homes"
  default_image: "pytorch"
  allow_custom_images: false
  default_ttl_seconds: 86400
  default_idle_timeout_seconds: 7200
  cleanup_interval_seconds: 60
  host_address: "127.0.0.1"
  jupyter_port_start: 8888
  jupyter_port_end: 8988
  vscode_port_start: 8443
  vscode_port_end: 8543
  default_env:
    PIP_DISABLE_PIP_VERSION_CHECK: "1"
  user_env:
    alice:
      GIT_AUTHOR_NAME: "Alice"
  images:
    - name: "pytorch"
      docker_image: "nvcr.io/nvidia/pytorch:24.09-py3"
      description: "PyTorch GPU workspace"
      default_gpus: 1
      default_cpus: 4
      default_memory_mb: 16384
      supports_jupyter: true
      supports_vscode: true
```

## CLI Quick Reference

```bash
tasch workspace images
tasch workspace env set HF_HOME=/workspace/.cache/hf
tasch workspace create --name dev --image pytorch --gpus 1 --jupyter --vscode
tasch workspace list
tasch workspace status dev
tasch workspace jupyter status dev
tasch workspace vscode stop dev
tasch workspace stop dev
tasch workspace start dev
tasch workspace delete dev            # preserves persistent home directory
tasch workspace cleanup             # admin: reap expired/idle workspaces
```
