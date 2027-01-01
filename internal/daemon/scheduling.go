package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/deziss/tasch/internal/logging"
	"github.com/deziss/tasch/internal/policy"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/hashicorp/memberlist"
)

// --- Scheduling ---

const gangTimeout = 5 * time.Minute

func dispatchLoop(ctx context.Context, srv *schedulerServer) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			schedulingTick(srv)
		case <-ctx.Done():
			return
		}
	}
}

// schedulingTick runs one scheduling cycle: gang groups, then the highest-priority single
// job, then backfill.
//
// Each phase is its own function on purpose. The phases previously shared one switch arm, and
// the early `continue`s meant to skip only the direct-match phase skipped backfill along with
// it — so a gang rank sitting at the head of the heap stopped the entire cluster from
// dispatching, permanently if the rank was orphaned by a restart.
func schedulingTick(srv *schedulerServer) {
	tickStart := time.Now()
	defer func() { schedulingTickDuration.Observe(time.Since(tickStart).Seconds()) }()

	srv.lastTick.Store(time.Now().UnixNano())

	// Followers must not schedule. Two masters dispatching from the same queue would each send
	// the same job to a different node, and both would run it.
	if !srv.state.IsLeader() {
		return
	}
	updateSchedulerGauges(srv)
	// Acting on changes that are not on disk would spread them to workers and dependent jobs, where
	// a restart cannot take them back.
	if srv.persist.Err() != nil {
		return
	}
	// A drain waits for running jobs to finish, so it must not start more of them. Queued jobs
	// stay queued and run after the restart.
	if srv.draining.Load() {
		return
	}
	failDoomedDependents(srv)
	dispatchGangGroups(srv)
	if srv.persist.Err() != nil {
		return
	}

	members := srv.clusterMembers()

	// Quota usage is counted once per tick, not once per candidate node. It depends only on
	// what is running, which does not change while a single tick decides where one job goes.
	adm := newAdmission(srv)

	// One dispatch per tick: if the top job went out, leave backfill for the next cycle so a
	// full queue cannot starve the head.
	if dispatchTopJob(srv, members, adm) || srv.persist.Err() != nil {
		return
	}

	// Nothing could be placed at the head. If the cluster is full of work this job outranks,
	// make room — otherwise priority stops meaning anything at exactly the moment it matters.
	// The eviction only frees resources; the next tick does the placing, so dispatch stays the
	// responsibility of one path rather than two.
	if srv.cfg.Preemption.Enabled {
		if head := srv.queue.PeekRunnable(); head != nil {
			if ok, _ := srv.policy.AdmitDispatch(head, adm.accounts, adm.partitions); ok {
				if preemptFor(srv, head, members) {
					return
				}
			}
		}
	}

	backfillOntoIdleNodes(srv, members, adm)
}

// admission is the quota state one scheduling tick decides against.
type admission struct {
	accounts   map[string]policy.Usage
	partitions map[string]int
}

func newAdmission(srv *schedulerServer) *admission {
	running := srv.queue.RunningJobs()
	return &admission{
		accounts:   srv.policy.AccountUsage(running),
		partitions: policy.PartitionUsage(running),
	}
}

// failDoomedDependents fails queued jobs that can never become eligible.
//
// A job whose dependency failed under "afterok" is not waiting for anything: no future event
// can release it. Left alone it sits QUEUED forever, holding a queue slot and telling its
// submitter nothing. Failing it with the reason is the only outcome that is true.
func failDoomedDependents(srv *schedulerServer) {
	doomed := srv.queue.DoomedQueued()
	if len(doomed) == 0 {
		return
	}
	for jobID, reason := range doomed {
		full := "dependency not satisfiable: " + reason
		job, ok := srv.state.FailQueued(jobID, full)
		if !ok || job == nil {
			continue
		}
		srv.appendLog(jobID, "ERROR", full)
		logging.Job(jobID).Warn("failed before starting", "reason", reason, "user", job.User)
		jobsCompletedTotal.WithLabelValues(job.User, "FAILED").Inc()
	}
}

func updateSchedulerGauges(srv *schedulerServer) {
	queueDepth.Set(float64(srv.queue.QueueLen()))
	runningJobs.Set(float64(len(srv.queue.RunningJobs())))
	clusterNodes.Set(float64(len(srv.clusterMembers())))
	groupsPending.Set(float64(len(srv.queue.PendingGroups())))

	// Per-state counts, so a backlog of failures is visible without querying the API.
	counts := map[string]int{
		scheduler.StateQueued:    0,
		scheduler.StateRunning:   0,
		scheduler.StateCompleted: 0,
		scheduler.StateFailed:    0,
		scheduler.StateCancelled: 0,
	}
	for _, job := range srv.queue.ListJobs("") {
		counts[job.State]++
	}
	for state, n := range counts {
		jobsByState.WithLabelValues(state).Set(float64(n))
	}

	// Export what the tracker actually holds, so "the cluster is full" can be distinguished
	// from "the scheduler stopped placing work".
	for node, used := range srv.gpuTracker.UsageByNode() {
		gpusAllocated.WithLabelValues(node).Set(float64(used))
	}
}

// dispatchTopJob tries to place the highest-priority single job, reporting whether it
// dispatched one.
//
// A gang rank at the head is not dispatchable here — it belongs to dispatchGangGroups — so
// this reports false and lets backfill proceed rather than stalling the cycle.
func dispatchTopJob(srv *schedulerServer, members []*memberlist.Node, adm *admission) bool {
	// Choose on the leader, then replicate the choice.
	//
	// Matching involves CEL evaluation against live cluster membership, none of which is
	// deterministic across replicas or expressible in a log entry. Deciding "this job goes to
	// that node" here and replicating it as a fact keeps every replica's state identical without
	// any of that.
	// PeekRunnable, not Peek. A job at the head waiting on a dependency, or held back by its
	// array's concurrency cap, can never be placed — offering it every tick would starve
	// everything behind it, which is exactly how a gang rank at the head used to wedge the
	// whole cluster.
	topJob := srv.queue.PeekRunnable()
	if topJob == nil || topJob.GroupID != "" {
		return false
	}

	// Quota is a property of the job and its account, not of any node, so it is settled before
	// the node search rather than inside it. Returning false lets backfill look past this job
	// at one whose account still has room; without that, a single over-quota job at the head
	// would idle the whole cluster.
	if ok, reason := srv.policy.AdmitDispatch(topJob, adm.accounts, adm.partitions); !ok {
		logging.Job(topJob.ID).Debug("held at the head of the queue", "reason", reason)
		return false
	}

	selectedNode := ""
	for _, member := range members {
		if len(member.Meta) == 0 || srv.cb.IsBlocked(member.Name) || srv.cordons.IsCordoned(member.Name) {
			continue
		}
		if !canDispatchResources(srv, member, topJob) {
			continue
		}
		if match, evalErr := srv.eval.Match(topJob.Requirement, string(member.Meta)); evalErr == nil && match {
			// Canonical, because the name returned here is used to address the worker on the
			// dispatch bus and to key the resource tracker, both of which are keyed canonically.
			selectedNode = canonicalNode(member.Name)
			break
		}
	}
	if selectedNode == "" {
		return false
	}

	// Dispatch removes the job and marks it running as one replicated step, so a concurrent
	// submit or cancel cannot substitute a different job for the one just matched.
	job, attempt, ok := srv.state.Dispatch(topJob.ID, selectedNode)
	if !ok || job == nil {
		return false
	}
	if !srv.dispatchesSaved() {
		srv.undoDispatch(job.ID, selectedNode, attempt, dispatchNotSaved)
		return false
	}

	dispatchJob(srv, job, selectedNode, attempt)
	return true
}

// backfillOntoIdleNodes places a lower-priority job on the first node that can take one.
func backfillOntoIdleNodes(srv *schedulerServer, members []*memberlist.Node, adm *admission) {
	for _, member := range members {
		if len(member.Meta) == 0 || srv.cb.IsBlocked(member.Name) || srv.cordons.IsCordoned(member.Name) {
			continue
		}
		memberMeta := string(member.Meta)
		memberName := canonicalNode(member.Name)
		// Pick a candidate read-only, then replicate the dispatch of that specific job.
		candidate := srv.queue.FindQueued(func(j *scheduler.Job) bool {
			if j.GroupID != "" {
				return false
			}
			if ok, _ := srv.policy.AdmitDispatch(j, adm.accounts, adm.partitions); !ok {
				return false
			}
			if !canDispatchResources(srv, member, j) {
				return false
			}
			match, err := srv.eval.Match(j.Requirement, memberMeta)
			return err == nil && match
		})
		if candidate == nil {
			continue
		}

		job, attempt, ok := srv.state.Dispatch(candidate.ID, memberName)
		if !ok || job == nil {
			continue
		}
		if !srv.dispatchesSaved() {
			srv.undoDispatch(job.ID, memberName, attempt, dispatchNotSaved)
			return
		}
		logging.Job(job.ID).Info("backfilled", "node", memberName)
		srv.appendLog(job.ID, "INFO", fmt.Sprintf("Backfilled onto %s", memberName))
		dispatchJob(srv, job, memberName, attempt)
		return
	}
}

// canDispatchResources checks GPUs, CPUs, and Memory capacities on the node.
func canDispatchResources(srv *schedulerServer, member *memberlist.Node, job *scheduler.Job) bool {
	// A partition is a promise about which nodes a job runs on. Checking it before the resource
	// arithmetic also means a job never lands somewhere its operator excluded just because that
	// node happened to have room.
	if !srv.policy.MatchesPartition(job.Partition, string(member.Meta)) {
		return false
	}

	// Reservations, which also cover the window *before* one opens: a job that could still be
	// running when a maintenance window starts must not be placed on that node now. That is what
	// drains the node in time without anyone having to cordon it early and waste the interval.
	//
	// Checked against the canonical name: a reservation's node list is typed by an operator while
	// member.Name is what the node advertised, and on a Windows worker those differ in case.
	memberNode := canonicalNode(member.Name)
	if ok, _ := srv.reservations.Admits(memberNode, job.User, job.Account,
		job.WalltimeSeconds, time.Now()); !ok {
		return false
	}

	var ad map[string]interface{}
	if len(member.Meta) > 0 {
		if err := json.Unmarshal(member.Meta, &ad); err != nil {
			// A node advertising unparseable metadata must not be treated as a node with
			// unlimited free resources, which is what an all-zero ad amounted to.
			slog.Warn("ignoring node with unparseable class ad", "node", memberNode, "error", err)
			return false
		}
	}

	// 1. Check GPUs
	if job.GPUsRequired > 0 {
		total, _ := ad["gpu_count"].(float64)
		if int(total) < job.GPUsRequired {
			return false
		}
		if srv.gpuTracker.AvailableGPUs(memberNode, int(total)) < job.GPUsRequired {
			return false
		}
	}

	// 2. Check CPUs
	if job.CPUsRequired > 0 {
		total, _ := ad["cpu_cores"].(float64)
		if int(total) < job.CPUsRequired {
			return false
		}
		if srv.gpuTracker.AvailableCPUs(memberNode, int(total)) < job.CPUsRequired {
			return false
		}
	}

	// 3. Check Memory
	if job.MemoryRequiredMB > 0 {
		total, _ := ad["total_memory_mb"].(float64)
		if int(total) < job.MemoryRequiredMB {
			return false
		}
		if srv.gpuTracker.AvailableMemory(memberNode, int(total)) < job.MemoryRequiredMB {
			return false
		}
	}

	return true
}
