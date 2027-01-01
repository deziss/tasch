# Milestone 1: state you can trust

Status: draft, waiting for approval. Base: `hardening/v0.11.1`.

## Why

Tasch confirms a job before saving it. In a test that killed a real master over and over, with a
simulated 1 ms disk delay and clients submitting as fast as they could, confirmed jobs were lost in
all 65 cycles, often the most recent 1,000. At one job every 100 ms it was 1 cycle in 40. When the
disk was full or returned errors, the master went on confirming jobs it could not save.

Running several masters does not help today: a new leader forgets GPU assignments, retry timers and
unconfirmed dispatches, and the masters can disagree with each other.

**Goal:** once Tasch says yes, a crash, full disk or leader change cannot undo it.

**Out of scope:** jobs surviving a worker restart, live logs, single sign-on, the faster scheduler.
Those are later milestones.

## Approaches

### How to get there

| | Trade-off |
|---|---|
| **A. Three releases (recommended)** | The data loss is fixed first, in a small release. Multi-master comes last, on a base already proven with one master. |
| B. One release, as first planned | Fewer upgrades, but the data-loss bug stays until everything is done. |

### Which Raft library

The first plan kept `hashicorp/raft`. Research since then found open bugs in its latest release,
v1.8.0, that break the guarantee we need:

- [#695](https://github.com/hashicorp/raft/issues/695): masters can end up with different data. Found
  in July 2026; the maintainer working on it left in October; a user hit it on v1.8.0 on 30 December.
- [#742](https://github.com/hashicorp/raft/issues/742): a master can vote twice in one election.
- [#733](https://github.com/hashicorp/raft/issues/733) and
  [#721](https://github.com/hashicorp/raft/issues/721): a master can apply changes that were never
  agreed.

Only multi-master clusters are affected by these four.

| | Trade-off |
|---|---|
| **A. etcd's `raft` v3.7 with etcd's own log storage (recommended)** | Used by etcd, and so by Kubernetes. Its open safety reports concern optional features we would leave off: asynchronous storage and joint membership changes. We write the event loop, the network layer and snapshot transfer, which is new code that can have bugs of its own. |
| B. Stay on `hashicorp/raft` | Least work. Multi-master stays experimental until the bugs are fixed upstream, and we don't control when that is. |
| C. Ship single-master on B, switch to A later | Fast start, but every installation changes its on-disk format twice. |

Speed did not decide this: the benchmark was limited by the test disk, not by the libraries.

## Release 1: v0.11.2, save before confirming

A small fix to the current storage, for single-master installations.

- Submit, cancel and a worker's result are answered only after `tasch.db` has saved the change.
- One writer saves everything that is waiting in a single disk write, so many clients share its cost.
  It always writes a job's latest state, so an older state can no longer overwrite a newer one.
- If a save fails, the client gets an error saying the outcome is unknown. The master then refuses
  new work and reports itself not ready until a save succeeds.
- A job waiting for a retry no longer counts as failed for the jobs that depend on it.
- The kill test and the disk-fault tests go into CI with this release.

Submitting gets slower by about one disk write.

## Release 2: v0.12, one master on a replicated log

Every master keeps its state in a Raft log plus snapshots, with one member by default. There is one
write path; `Direct`, the background write channel and the change hooks are deleted.

**Commands.** Each change is one protobuf command with a format version, the leader's time, the
request ID and the caller. Applying it uses only the command and the existing state: no clock, no
random values, no per-machine settings. Limits such as the queue size are checked before proposing.
An unknown or unreadable command stops the master instead of being skipped.

**Combined changes.** These become one command each, so a crash cannot leave them half done:

- a gang and its jobs; a gang's dispatch to all its nodes
- a dispatch and its GPU, CPU and memory allocation
- a result and its usage, retry time, dead letter, group change and dependants
- a lost worker and everything it was running

**Newly replicated:** usage, dead letters, GPU allocations, retry times, unacknowledged dispatches,
and per-user environments. **Kept in memory on purpose:** the circuit breaker and live log lines.

**Ordering.** A dispatch is sent to a worker only after it is committed. No scheduler lock is held
while waiting for a commit, and a slow disk must not make the scheduler look dead. Results carry the
attempt number, which is checked when the command is applied.

**Retries.** A submission can carry a request ID; the CLI always sends one. The same ID returns the
first job instead of creating another, and the same ID with different content is an error. IDs are
kept for 24 hours of log time, up to 100,000 of them.

**Job output.** The log keeps the last 256 KiB of a job's output, down from 3 MiB. Large entries
delay the log for everyone. Full output returns in the next milestone, stored on the worker.

**Large arrays** are stored as one template plus an index range, not as one entry per task.

**Snapshots.** State is copied under the lock and written outside it. A snapshot is synced, renamed
into place and its directory synced before any log is deleted.

**Upgrade.** On first start Tasch reads `tasch.db` without changing it, builds the new state in a
temporary directory, checks it, and renames it into place. A crash before the rename starts again; a
crash after it is complete. Going back to v0.11 means using the old `tasch.db`, without any jobs
submitted since.

## Release 3: v0.13, several masters

- **Network:** a separate port, TLS 1.3 in both directions, and a certificate name only masters hold.
  A worker's certificate is refused. Multi-master does not start without it.
- **New leader:** schedules only after it has applied everything and compared running jobs with the
  workers. A leader that loses contact with the majority stops dispatching.
- **Lost contact mid-write:** the client is told the outcome is unknown and retries with the same
  request ID. Today it is told the write did not happen, which can be wrong.
- **Lost workers** are handled only by the leader, through the log.
- **Reads** such as job status go to the leader and are confirmed with the majority.
- **Membership:** `tasch masters list|add|remove`. A new master copies the state first and votes only
  once it has caught up. One change at a time. Tasch never removes a master by itself.
- **Recovery:** `tasch masters recover` rebuilds from one survivor. It works only with the masters
  stopped, makes a backup, and says what may be lost.
- **Shutdown** hands leadership over first.
- **Existing multi-master clusters** need one full stop. One master converts, the others join empty.
- The "experimental" label goes only when the acceptance tests below pass.

Later releases in the roadmap move up by one number.

## Testing

| Where | What |
|---|---|
| Every PR, in process | Random command sequences applied by several replicas at different times must give identical state. |
| Every PR, real processes, about 5 minutes | Kill the master repeatedly with a slowed disk; full disk; failed syncs; freeze. From v0.13, network partitions and leader kills. |
| Nightly | Longer runs, mixed faults, and lost unsynced data, which killing a process does not simulate. |

Histories are checked with Porcupine for submit, status and cancel, and with plain rules for the
rest: confirmed jobs exist, final results never change, one accepted result per attempt, replicas are
equal. Partitions use Linux network namespaces, because a TCP proxy cannot cut the gossip traffic.

These tests find violations; they cannot prove there are none.

## Acceptance

- v0.11.2 and v0.12: 1,000 kill cycles with no confirmed job lost; no job confirmed that a full or
  failing disk did not save.
- v0.12: a v0.11 database with 100,000 jobs upgrades, including when killed at each step.
- v0.13: 1,000 leader kills and partitions with no confirmed job lost, no GPU booked twice and no
  difference between masters; a new leader dispatches within 10 seconds on a healthy disk.

## Order of work

`master.go` is split into files first, moving code only. Then each item above is its own pull request
with a test that failed before it.

## Known risks

- Our own Raft event loop and network layer are new code. They are kept small, and the fault tests
  come before the feature.
- `tasch.db` holds job environments in plain text, and so will the log until Milestone 3 encrypts
  them. Files are readable only by the service account.
- Slow disks limit submissions. The development laptop managed only 2 synced writes per second while
  busy, so the start-up check should measure the disk and warn.
