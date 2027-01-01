package daemon

import (
	"context"
	"maps"
	"slices"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/policy"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *schedulerServer) GetJobStatus(ctx context.Context, req *pb.GetJobStatusRequest) (*pb.GetJobStatusResponse, error) {
	caller := auth.FromContext(ctx)
	job := s.findJob(req.JobId)
	if job == nil || !s.canView(caller, job.User, job.Account) {
		// One answer for both, before anything else is done for the job: the caller must not learn
		// that it exists.
		return &pb.GetJobStatusResponse{JobId: req.JobId, State: "NOT_FOUND"}, nil
	}

	// A state that a crash could still undo must not be shown as fact.
	saveCtx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	if err := s.persist.JobSaved(saveCtx, req.JobId); err != nil {
		return nil, status.Errorf(codes.Unavailable, "job %s has changes that are not saved yet: %v", req.JobId, err)
	}

	resp := jobStatus(job)
	if group, ok := s.queue.GetGroup(job.GroupID); ok {
		resp.NumNodes, resp.MasterPort = int32(group.NumNodes), int32(group.MasterPort)
	}
	resp.CanCancel = !scheduler.IsTerminal(job.State) && auth.CanAccessJob(caller, job.User)
	if job.State == scheduler.StateQueued {
		resp.BlockedReason = s.blockedReason(job)
	}
	return resp, nil
}

// findJob returns a job from memory, or from disk if the scheduler has forgotten it, or nil.
func (s *schedulerServer) findJob(id string) *scheduler.Job {
	if job, ok := s.queue.GetJob(id); ok {
		return job
	}
	if s.store == nil {
		return nil
	}
	if job, err := s.store.GetJob(id); err == nil {
		return job
	}
	if job, err := s.store.GetDeadLetter(id); err == nil {
		return job
	}
	return nil
}

// blockedReason says what a queued job is waiting for. "QUEUED" on its own does not distinguish a job
// the cluster is too busy for from one that is waiting on something specific.
func (s *schedulerServer) blockedReason(job *scheduler.Job) string {
	if eligible, reason := s.queue.Eligibility(job.ID); eligible != scheduler.EligibleNow {
		return reason
	}
	running := s.queue.RunningJobs()
	if ok, reason := s.policy.AdmitDispatch(job, s.policy.AccountUsage(running), policy.PartitionUsage(running)); !ok {
		return reason
	}
	return s.waitingReason(job)
}

// jobStatus describes a job in full. Of its environment it gives only the names: the values may be
// secrets.
func jobStatus(j *scheduler.Job) *pb.GetJobStatusResponse {
	resp := &pb.GetJobStatusResponse{
		JobId: j.ID, State: j.State, WorkerNode: j.WorkerNode, Command: j.Command, Output: j.Output, Error: j.Error,
		SubmitTime: unixOrZero(j.SubmitTime), StartTime: unixOrZero(j.StartTime), EndTime: unixOrZero(j.EndTime),
		GroupId: j.GroupID, DependsOn: j.DependsOn, DependencyMode: j.DependencyMode,
		ArrayId: j.ArrayID, ArrayIndex: int32(j.ArrayIndex), ArraySpec: j.ArraySpec,
		Partition: j.Partition, Account: j.Account, User: j.User,
		Priority:    int32(j.BasePriority), // as submitted, without the fair-share penalty
		Requirement: j.Requirement, GpusRequired: int32(j.GPUsRequired), CpusRequired: int32(j.CPUsRequired),
		MemoryRequiredMb: int32(j.MemoryRequiredMB), WalltimeSeconds: int32(j.WalltimeSeconds),
		EnvNames:   slices.Sorted(maps.Keys(j.EnvVars)),
		RetryCount: int32(j.RetryCount), MaxRetries: int32(j.MaxRetries), NotBefore: unixOrZero(j.NotBefore),
	}
	for _, a := range j.Attempts {
		resp.Attempts = append(resp.Attempts, &pb.JobAttempt{
			Attempt: a.Number, WorkerNode: a.WorkerNode, StartTime: unixOrZero(a.StartTime), EndTime: unixOrZero(a.EndTime),
			Outcome: a.Outcome, Reason: a.Reason,
		})
	}
	return resp
}

// unixOrZero gives 0 for a time that is not set. Its Unix time would show as the year 1.
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
