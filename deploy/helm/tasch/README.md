# Tasch on Kubernetes

One master (a StatefulSet with a volume) and a worker on each selected node (a DaemonSet). Needs
Kubernetes 1.33 or later; user namespaces, on by default here, also need Linux 6.3 and containerd 2.0
or CRI-O 1.25 on the nodes. NFS volumes cannot be used in a user namespace.

Login, TLS for gRPC and gossip encryption are always on. The chart creates no passwords: you give
it Secrets.

## Install

```bash
kubectl create namespace tasch

# Who may log in. Keep the admin token; the chart never shows it.
ADMIN=$(openssl rand -hex 32)
WORKER=$(openssl rand -hex 32)
cat > principals.yaml <<END
principals:
  - {name: admin, token: "$ADMIN", role: admin}
  - {name: workers, token: "$WORKER", role: worker}
END
kubectl -n tasch create secret generic tasch-principals --from-file=principals.yaml
kubectl -n tasch create secret generic tasch-worker-token --from-literal=token="$WORKER"
kubectl -n tasch create secret generic tasch-gossip --from-literal=gossip.key="$(openssl rand -base64 32)"
rm principals.yaml

helm install tasch deploy/helm/tasch -n tasch \
  --set auth.principalsSecret.name=tasch-principals \
  --set auth.workerTokenSecret.name=tasch-worker-token \
  --set gossip.secret.name=tasch-gossip \
  --set tls.certManager.enabled=true --set tls.certManager.selfSigned=true
```

Without cert-manager, make two certificates from one CA, put each in a Secret with the keys
`tls.crt`, `tls.key` and `ca.crt`, and set `tls.server.secretName` and `tls.worker.secretName`. The
server certificate needs the names `<release>-tasch-master.<namespace>.svc`,
`<release>-tasch-master-headless.<namespace>.svc` and `localhost` (just `<release>-master...` when
the release name contains "tasch").

The workers need a certificate because Tasch refuses a TLS config without one. The master does not
ask for client certificates: the CLI cannot present one yet.

## Use

Port-forward `svc/<name>-master` on 50051 and give your local CLI a config:

```yaml
master_addr: localhost
tls: {enabled: true, ca_file: ca.crt}   # ca.crt from the server Secret
```

```bash
TASCH_AUTH_TOKEN=$ADMIN tasch --config client.yaml nodes
```

Jobs run inside the worker container, as the worker's image has them. The published image has a
shell and little else, so build your own `FROM` it (or any image containing `tasch`) with what your
jobs need, and set `worker.image`.

## What a job can do, and what does not work in a pod

The default worker pod is not privileged: a user namespace, a non-root user, no capabilities, the
runtime's default seccomp and AppArmor profiles, a read-only root filesystem, no service account
token. It protects the node from jobs. It does not protect jobs from each other or from the worker:

- **No sandbox.** `sandbox.mode: private` and `strict` cannot start a job in this pod. A job runs as
  the worker's user, and can read the workers' token and the gossip key. With the token it can ask
  for the work meant for any node, environment variables included. **Give accounts only to people you
  would give a shell on every worker.**
- **No per-job limits.** The container's cgroup is read-only, so `--cpus` and `--memory` only guide
  placement. The pod's limits are the only bound. The master sees the whole node's CPU and memory,
  not those limits, so it can place more than fits; a job that passes the memory limit takes the
  worker and every job on it. Lower `worker.maxConcurrentJobs`, or raise the limits.

Both can be had without a privileged container, at the price of a less restricted worker pod, which
you accept with `worker.allowRelaxedPodSecurity: true`. The user namespace stays, so root in the pod
is an ordinary user on the node.

| Setting | Worker runs as | Added | seccomp | AppArmor, /proc |
|---|---|---|---|---|
| default | uid 10001 | nothing | runtime default | default |
| `sandbox.mode: private` | root in the pod | SYS_ADMIN, SETPCAP | runtime default | off, unmasked |
| `sandbox.mode: strict` | root in the pod | SYS_ADMIN, SETPCAP | **off** | off, unmasked |
| `jobLimits` alone | root in the pod | nothing | **off** | default |

- `strict` needs `pivot_root`, which the default seccomp profile refuses. Strict jobs then have no
  syscall filter at all, so the node's kernel is more exposed than with the default pod. To filter
  anyway, install a profile on the nodes that allows what the runtime default does plus `pivot_root`,
  and set `worker.seccompProfile: {type: Localhost, localhostProfile: ...}`.
- Job limits need a writable cgroup: `jobLimits: cgroupOptions` on Kubernetes 1.38 with the
  `CgroupOptions` feature gate (alpha), or `jobLimits: runtimeClass` with `worker.runtimeClassName`
  naming a containerd handler that sets `cgroup_writable = true` (containerd 2.1). The default
  seccomp profile answers `clone3` with "function not implemented" to a process without SYS_ADMIN,
  and then **no job starts**; that is why it is off. Without a sandbox, jobs are root in the pod and
  can change their own limits.
- A namespace that enforces the Pod Security `baseline` or `restricted` standard refuses the relaxed
  pod.

How far this is tested: the sandbox's needs for capabilities, seccomp and AppArmor were found with
Docker, which gives no user namespace or masked-`/proc` behaviour like a kubelet's. The chart's CI
tries `private`, `strict` and runtime-class limits on kind; check the result for your release, and
run a test job on your own nodes. `cgroupOptions` has not been run anywhere.

## GPUs

Set `worker.gpu.enabled`, and a `worker.image` with glibc: the device plugin injects `nvidia-smi`,
which cannot run on the Alpine image, so the worker would report no GPUs. Add `nodeSelector`,
`tolerations` and `runtimeClassName` as your GPU nodes need. One release has one kind of worker; GPU
workers with a user namespace need a driver stack that supports it. GPUs have not been tested.

## Restarts and upgrades

- **Master:** restarts are safe. Queued jobs are on its volume, running jobs stay on the workers,
  which report to the new master.
- **Workers:** a deleted or restarted worker pod fails its running jobs. So `helm upgrade` leaves
  workers running the old version (`updateStrategy: OnDelete`). Per node:

  ```bash
  tasch nodes drain <node> --reason upgrade   # wait until it runs nothing
  kubectl -n tasch delete pod <its worker pod>
  tasch nodes uncordon <node>
  ```

  A pod that is deleted while busy waits for its jobs, up to
  `worker.terminationGracePeriodSeconds`; the master may still send it new ones during that time. The
  new pod shows as down for up to about a minute. `kubectl drain` skips DaemonSet pods, and rebooting
  a node kills its jobs.
- **Secrets:** Tasch reads tokens, keys and certificates at start. After changing one, including a
  cert-manager renewal, restart the pods.
- **Uninstall** keeps the master's volume claim.

## Network policy

On by default (your network plugin must enforce it). Only the workers, and what you list in
`networkPolicy.clientFrom`, reach the gRPC port; `networkPolicy.metricsFrom` opens `/metrics`, which
has no login. Jobs may connect anywhere but link-local addresses; narrow `networkPolicy.workerEgress`
to restrict that. Workers accept any port from each other, for gossip and distributed jobs.

## Limits of this chart

- One master. It gossips from its pod's address, which must be a private one (RFC 1918 and similar),
  or it does not start.
- The HTTP API, MCP and workspaces are not exposed.
