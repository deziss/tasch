package daemon

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/deziss/tasch/internal/logging"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/hashicorp/memberlist"
)

func (s *schedulerServer) handleGroupCompletion(groupID, completedJobID string, success bool) {
	group, ok := s.queue.GetGroup(groupID)
	if !ok || group.State == "COMPLETED" || group.State == "FAILED" {
		return
	}
	if !success {
		slog.Warn("gang rank failed, cancelling siblings", "group_id", groupID, "job_id", completedJobID)
		for _, jid := range group.JobIDs {
			if jid == completedJobID {
				continue
			}
			job, jOk := s.cancelOrLog(jid, "another rank of the distributed job failed")
			if jOk && job != nil {
				s.stopAttempt(job)
			}
		}
		if err := s.state.SetGroupState(groupID, "FAILED"); err != nil {
			slog.Error("could not replicate group state change", "error", err)
		}
		return
	}
	allDone := true
	for _, jid := range group.JobIDs {
		j, jOk := s.queue.GetJob(jid)
		if !jOk {
			continue
		}
		if j.State == scheduler.StateQueued || j.State == scheduler.StateRunning {
			allDone = false
			break
		}
	}
	if allDone {
		if err := s.state.SetGroupState(groupID, "COMPLETED"); err != nil {
			slog.Error("could not replicate group state change", "error", err)
		}
		slog.Info("all gang ranks completed", "group_id", groupID)
	}
}

// dispatchGangGroups attempts to co-schedule every pending group, failing those past the
// gang timeout.
func dispatchGangGroups(srv *schedulerServer) {
	for _, group := range srv.queue.PendingGroups() {
		if !group.CreatedAt.IsZero() && time.Since(group.CreatedAt) > gangTimeout {
			slog.Warn("gang group timed out, failing all ranks",
				"group_id", group.GroupID, "num_nodes", group.NumNodes, "timeout", gangTimeout)
			for _, jid := range group.JobIDs {
				srv.cancelOrLog(jid, "timed out waiting for enough free nodes")
				srv.appendLog(jid, "ERROR", fmt.Sprintf("Gang group timed out waiting for %d free nodes within its account's quota", group.NumNodes))
			}
			if err := srv.state.SetGroupState(group.GroupID, "FAILED"); err != nil {
				slog.Error("could not replicate group state change", "error", err)
			}
			continue
		}
		tryDispatchGroup(srv, group)
		// Each gang would wait for the disk in vain, and hold up everything else meanwhile.
		if srv.persist.Err() != nil {
			return
		}
	}
}

func tryDispatchGroup(srv *schedulerServer, group *scheduler.JobGroup) {
	var queuedJobs []*scheduler.Job
	for _, jid := range group.JobIDs {
		job, ok := srv.queue.GetJob(jid)
		if ok && job.State == scheduler.StateQueued {
			queuedJobs = append(queuedJobs, job)
		}
	}
	if len(queuedJobs) != group.NumNodes {
		return
	}

	// The ranks start together, so their quota is checked together: each may fit alone when the
	// gang does not.
	adm := newAdmission(srv)
	if ok, reason := srv.policy.AdmitGroup(queuedJobs, adm.accounts, adm.partitions); !ok {
		slog.Debug("gang group held", "group_id", group.GroupID, "reason", reason)
		return
	}

	members := srv.clusterMembers()
	var matchedMembers []*memberlist.Node
	usedNodes := make(map[string]bool)

	for _, job := range queuedJobs {
		matched := false
		for _, member := range members {
			name := canonicalNode(member.Name)
			if usedNodes[name] || len(member.Meta) == 0 || srv.cb.IsBlocked(name) || srv.cordons.IsCordoned(name) {
				continue
			}
			if !canDispatchResources(srv, member, job) {
				continue
			}
			match, err := srv.eval.Match(job.Requirement, string(member.Meta))
			if err == nil && match {
				matchedMembers = append(matchedMembers, member)
				usedNodes[name] = true
				matched = true
				break
			}
		}
		if !matched {
			return
		}
	}

	rank0Addr := matchedMembers[0].Addr.String()
	slog.Info("dispatching gang group", "group_id", group.GroupID, "nodes", group.NumNodes, "rank0_addr", rank0Addr)

	// Decide and save the whole gang before sending any of it.
	type placed struct {
		job     *scheduler.Job
		node    string
		attempt int64
	}
	var ranks []placed
	done := srv.persist.Together()
	for i, job := range queuedJobs {
		// A gang's ranks must agree on node spelling too: MASTER_ADDR is an address, but the
		// node name is what the bus and the tracker key on.
		nodeName := canonicalNode(matchedMembers[i].Name)
		dispatched, attempt, ok := srv.state.Dispatch(job.ID, nodeName)
		if !ok || dispatched == nil {
			logging.Job(job.ID).Warn("gang rank could not be dispatched", "node", nodeName)
			continue
		}
		// MASTER_ADDR is decided here at dispatch time, so the scheduler's copy does not have it.
		job.EnvVars["MASTER_ADDR"] = rank0Addr
		dispatched.EnvVars = job.EnvVars
		ranks = append(ranks, placed{dispatched, nodeName, attempt})
	}
	if err := srv.state.SetGroupState(group.GroupID, "RUNNING"); err != nil {
		slog.Error("could not replicate group state change", "error", err)
	}
	done()

	saved := srv.dispatchesSaved()
	// A rank may have been lost meanwhile, which ends the gang.
	current, ok := srv.queue.GetGroup(group.GroupID)
	intact := ok && current.State == "RUNNING" && len(ranks) == len(queuedJobs)
	if !saved || !intact {
		defer srv.persist.Together()()
		why := dispatchNotSaved
		if !intact {
			why = "the distributed job lost a rank before it started"
		}
		for _, rank := range ranks {
			if !srv.undoDispatch(rank.job.ID, rank.node, rank.attempt, why) {
				intact = false
			}
		}
		next := "PENDING"
		if !intact {
			next = "FAILED"
			slog.Warn("gang lost a rank before it started, cancelling the others", "group_id", group.GroupID)
			for _, id := range group.JobIDs {
				if job, ok := srv.cancelOrLog(id, "another rank of the distributed job ended before it started"); ok {
					srv.stopAttempt(job)
					srv.appendLog(id, "ERROR", "Another rank of this distributed job ended before it started")
				}
			}
		}
		if err := srv.state.SetGroupState(group.GroupID, next); err != nil {
			slog.Error("could not replicate group state change", "error", err)
		}
		return
	}
	for i, rank := range ranks {
		dispatchJob(srv, rank.job, rank.node, rank.attempt)
		srv.appendLog(rank.job.ID, "INFO", fmt.Sprintf("Gang-scheduled: rank %d → %s (master=%s)", i, rank.node, rank0Addr))
	}
}
