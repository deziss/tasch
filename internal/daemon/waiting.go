package daemon

import (
	"fmt"
	"strings"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/hashicorp/memberlist"
)

// waitingReason says why no node takes a queued job that is otherwise free to start. It returns "" if
// nothing stands in the way, so that the job is only waiting for its turn.
//
// It evaluates the job against every node, so call it for one job on request, not for lists. It
// follows canDispatchResources and has to agree with it.
func (s *schedulerServer) waitingReason(job *scheduler.Job) string {
	if s.draining.Load() {
		return "the master is shutting down and starts no more jobs"
	}
	workers := s.workerMembers()
	if len(workers) == 0 {
		return "no worker node is connected"
	}

	matching := make(map[string]*memberlist.Node)
	for name, member := range workers {
		details := string(member.Meta)
		if parseNodeAd(member) == nil || !s.policy.MatchesPartition(job.Partition, details) {
			continue
		}
		if ok, err := s.eval.Match(job.Requirement, details); err == nil && ok {
			matching[name] = member
		}
	}
	if len(matching) == 0 {
		if job.Partition != "" {
			return fmt.Sprintf("no node in partition %q matches its requirements", job.Partition)
		}
		return "no node matches its requirements"
	}

	need := needsOf(job)
	total := func(name string) capacity { return nodeCapacity(matching[name]) }
	free := func(name string) capacity { return freeOn(s, name, total(name)) }

	var bigEnough []string
	for name := range matching {
		if need.missing(total(name)) == 0 {
			bigEnough = append(bigEnough, name)
		}
	}
	if len(bigEnough) == 0 {
		names := make([]string, 0, len(matching))
		for name := range matching {
			names = append(names, name)
		}
		return nodesMatch(len(names)) + need.lacking(names, total, resource.size, len(names) == 1)
	}

	// From here on, a node that could never run the job does not count as matching.
	var open []string
	cordoned, reserved, blocked := 0, 0, 0
	for _, name := range bigEnough {
		admitted, _ := s.reservations.Admits(name, job.User, job.Account, job.WalltimeSeconds, time.Now())
		switch {
		case s.cordons.IsCordoned(name):
			cordoned++
		case s.cb.IsBlocked(name):
			blocked++
		case !admitted:
			reserved++
		default:
			open = append(open, name)
		}
	}
	var fitting int
	for _, name := range open {
		if need.missing(free(name)) == 0 {
			fitting++
		}
	}

	if job.GroupID != "" {
		return s.gangWaitingReason(job, len(bigEnough), fitting)
	}
	if fitting > 0 {
		return ""
	}

	var held []string
	for _, h := range []struct {
		n    int
		what string
	}{{cordoned, "cordoned"}, {reserved, "reserved"}, {blocked, "blocked after repeated failures"}} {
		if h.n > 0 {
			held = append(held, fmt.Sprintf("%s %s", countAre(h.n), h.what))
		}
	}
	matched := nodesMatch(len(bigEnough))
	switch {
	case len(open) == 0:
		return matched + ", but " + strings.Join(held, ", ")
	case len(held) == 0:
		return matched + need.lacking(open, free, resource.free, len(open) == 1)
	case len(open) == 1:
		return matched + ", " + strings.Join(held, ", ") + ", the other does not have " + need.scarce(open, free, resource.free)
	default:
		return matched + ", " + strings.Join(held, ", ") + ", none of the others has " + need.scarce(open, free, resource.free)
	}
}

// gangWaitingReason is waitingReason for a rank of a distributed job. Its ranks start together, each
// on a node of its own.
func (s *schedulerServer) gangWaitingReason(job *scheduler.Job, matching, free int) string {
	group, ok := s.queue.GetGroup(job.GroupID)
	if !ok {
		return ""
	}
	if matching < group.NumNodes {
		return fmt.Sprintf("needs %d nodes at once, only %d match", group.NumNodes, matching)
	}
	if free < group.NumNodes {
		return fmt.Sprintf("needs %d nodes at once, %s free", group.NumNodes, countAre(free))
	}
	var ranks []*scheduler.Job
	for _, id := range group.JobIDs {
		if rank, ok := s.queue.GetJob(id); ok && rank.State == scheduler.StateQueued {
			ranks = append(ranks, rank)
		}
	}
	adm := newAdmission(s)
	_, reason := s.policy.AdmitGroup(ranks, adm.accounts, adm.partitions)
	return reason
}

// resource is an amount of one kind of resource that a job needs.
type resource struct {
	amount int
	in     func(capacity) int
	kind   string
}

// needs are the resources a job reserves, leaving out those it does not ask for.
type needs []resource

func needsOf(job *scheduler.Job) needs {
	var n needs
	for _, r := range []resource{
		{job.GPUsRequired, func(c capacity) int { return c.gpus }, "GPU"},
		{job.CPUsRequired, func(c capacity) int { return c.cpus }, "CPU"},
		{job.MemoryRequiredMB, func(c capacity) int { return c.memMB }, "memory"},
	} {
		if r.amount > 0 {
			n = append(n, r)
		}
	}
	return n
}

// missing counts the resources that c has too little of.
func (n needs) missing(c capacity) int {
	missing := 0
	for _, r := range n {
		if r.in(c) < r.amount {
			missing++
		}
	}
	return missing
}

// lacking ends a sentence about nodes of which none has enough.
func (n needs) lacking(nodes []string, has func(string) capacity, describe func(resource) string, only bool) string {
	if only {
		return ", but it does not have " + n.scarce(nodes, has, describe)
	}
	return ", none has " + n.scarce(nodes, has, describe)
}

// scarce names what none of the nodes has enough of. If some node has enough of each resource, but
// none of all, it names them all.
func (n needs) scarce(nodes []string, has func(string) capacity, describe func(resource) string) string {
	var scarce, all []string
	for _, r := range n {
		all = append(all, describe(r))
		enough := false
		for _, name := range nodes {
			if r.in(has(name)) >= r.amount {
				enough = true
				break
			}
		}
		if !enough {
			scarce = append(scarce, describe(r))
		}
	}
	if len(scarce) > 0 {
		return strings.Join(scarce, " or ")
	}
	return strings.Join(all, " and ") + " at once"
}

func (r resource) size() string { return r.describe("") }
func (r resource) free() string { return r.describe("free ") }

func (r resource) describe(free string) string {
	if r.kind == "memory" {
		return fmt.Sprintf("%d MB of %smemory", r.amount, free)
	}
	s := fmt.Sprintf("%d %s%s", r.amount, free, r.kind)
	if r.amount != 1 {
		s += "s"
	}
	return s
}

func nodesMatch(n int) string {
	if n == 1 {
		return "1 node matches"
	}
	return fmt.Sprintf("%d nodes match", n)
}

func countAre(n int) string {
	if n == 1 {
		return "1 is"
	}
	return fmt.Sprintf("%d are", n)
}
