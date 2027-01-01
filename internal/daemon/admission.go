package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/deziss/tasch/internal/ha"
	"github.com/deziss/tasch/internal/policy"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// submission is what every kind of job submission has in common.
type submission struct {
	requirement string
	user        string // as requested; the authenticated name wins
	account     string
	partition   string
	priority    int32
	walltime    int32
	gpus        int32
	cpus        int32
	memoryMB    int32

	// jobs is how many jobs the submission adds: one, or an array's tasks, or a gang's ranks.
	jobs int
}

// admitted is a submission after identity, policy and defaults have been applied.
type admitted struct {
	user              string
	account           string
	partition         string
	basePriority      int // before fairshare and the partition's boost
	effectivePriority int
	walltime          int
	cpus              int
	memoryMB          int
}

// lockQuota serialises submissions while limits are configured, and returns the unlock function.
// Otherwise several submissions could each see room for one more job, or one more array.
func (s *schedulerServer) lockQuota() func() {
	if !s.policy.Enabled() {
		return func() {}
	}
	s.quotaMu.Lock()
	return s.quotaMu.Unlock
}

// admit decides whether a submission may be queued, and as what.
//
// Single jobs, arrays and distributed jobs all pass through here. Each used to check what its
// own handler remembered to check, which let distributed jobs skip accounts, partitions and
// quotas, and let an array of 100,000 tasks count as one job.
func (s *schedulerServer) admit(ctx context.Context, sub submission) (*admitted, error) {
	if s.draining.Load() {
		return nil, status.Error(codes.Unavailable, "master is draining, not accepting new jobs")
	}
	if err := s.persist.Err(); err != nil {
		return nil, status.Errorf(codes.Unavailable, "not accepting jobs because they cannot be saved: %v", err)
	}

	// Negative amounts are not harmless: one would count as spare capacity in the resource
	// arithmetic, and a negative GPU count panics the allocator.
	for _, field := range []struct {
		name  string
		value int32
	}{
		{"GPUs", sub.gpus}, {"CPUs", sub.cpus}, {"memory", sub.memoryMB}, {"walltime", sub.walltime},
	} {
		if field.value < 0 {
			return nil, status.Errorf(codes.InvalidArgument, "%s cannot be negative (got %d)", field.name, field.value)
		}
	}

	// Validate the requirement now. An expression that fails to compile used to be accepted,
	// then silently failed to match anything on every scheduling cycle forever — the job sat
	// QUEUED with no error, no log line, and no way for the submitter to find out why.
	if err := s.eval.Validate(sub.requirement); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cel_requirement: %v", err)
	}
	// Compiling is not the same as being satisfiable: `ad.os == "freebsd"` compiles and matches
	// nothing, which in a mixed-OS cluster is a mistake worth reporting at submit time.
	if err := s.checkSatisfiable(sub.requirement); err != nil {
		return nil, err
	}

	// Identity comes from the authenticated principal, never from the request. The --user flag
	// was unverified, so a client could evade its fairshare penalty by inventing a new name on
	// every submit, inflate another user's usage, or blow up Prometheus label cardinality with
	// unbounded values. When auth is disabled the principal is anonymous and the flag is still
	// honoured, preserving the previous behaviour.
	out := &admitted{user: principalUser(ctx, sub.user), basePriority: int(sub.priority)}
	if out.basePriority == 0 {
		out.basePriority = 10
	}

	// Resolve which pool this work belongs to and which account pays for it. Both are settled
	// once, at submit: a job must not change partition or account while it waits because someone
	// edited the configuration underneath it.
	var err error
	if out.account, err = s.policy.ResolveAccount(out.user, sub.account); err != nil {
		return nil, policyError(err)
	}
	partition, err := s.policy.ResolvePartition(sub.partition, out.user, out.account)
	if err != nil {
		return nil, policyError(err)
	}
	if partition != nil {
		out.partition = partition.Name
	}
	out.walltime, out.effectivePriority, err = policy.ApplyPartitionDefaults(
		partition, int(sub.walltime), out.basePriority+s.fairshare.CalculatePenalty(out.user))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.policy.AdmitQueued(out.account, s.policy.AccountUsage(s.queue.QueuedJobs()), sub.jobs); err != nil {
		return nil, status.Error(codes.ResourceExhausted, err.Error())
	}

	out.cpus, out.memoryMB = resourceRequest(sub.requirement, int(sub.cpus), int(sub.memoryMB))
	return out, nil
}

// enqueueError maps a failure to queue admitted work onto a gRPC error.
func (s *schedulerServer) enqueueError(what string, err error) error {
	var notLeader ha.ErrNotLeader
	if errors.As(err, &notLeader) {
		return leaderRedirect(s, err)
	}
	return status.Error(codes.ResourceExhausted, fmt.Sprintf("cannot queue %s: %v", what, err))
}
