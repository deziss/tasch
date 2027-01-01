package daemon

import (
	"context"
	"fmt"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/logging"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	maxCancelIDs      = 1000
	maxCancelFailures = 1000
)

// CancelJobs cancels several jobs, a whole array, or a whole distributed job.
//
// Like CancelJob it may be repeated: jobs that are already cancelled count as finished.
func (s *schedulerServer) CancelJobs(ctx context.Context, req *pb.CancelJobsRequest) (*pb.CancelJobsResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	jobs, resp, err := s.selectForCancel(ctx, req)
	if err != nil {
		return nil, err
	}

	stopped, err := s.cancelTogether(jobs, req.GroupId)
	// Also those cancelled before an error: nothing else would tell their workers.
	for _, job := range stopped {
		s.stopAttempt(job)
		s.appendLog(job.ID, "INFO", "Job cancelled by user")
	}
	if err != nil {
		return nil, leaderRedirect(s, err)
	}
	// Also when there was nothing to cancel: what ended those jobs may not be saved.
	if err := s.confirmSaved(ctx, "cancelling jobs"); err != nil {
		return nil, err
	}
	resp.Cancelled = int32(len(stopped))
	resp.AlreadyFinished = int32(len(jobs) - len(stopped))
	return resp, nil
}

// cancelTogether cancels jobs in one save and returns those that had not finished. A task may be
// dispatched, retried or finished at the same time, so what counts is its state at its own turn.
func (s *schedulerServer) cancelTogether(jobs []string, groupID string) (stopped []*scheduler.Job, err error) {
	defer s.persist.Together()()
	for _, id := range jobs {
		job, ok, err := s.state.Cancel(id)
		if err != nil {
			return stopped, err
		}
		if ok {
			stopped = append(stopped, job)
		}
	}
	if groupID != "" && len(stopped) > 0 {
		// Otherwise the scheduler would go on waiting for nodes for it.
		return stopped, s.state.SetGroupState(groupID, "FAILED")
	}
	return stopped, nil
}

// selectForCancel returns the jobs a request names that the caller may cancel, and a response holding
// what is known about the others.
func (s *schedulerServer) selectForCancel(ctx context.Context, req *pb.CancelJobsRequest) ([]string, *pb.CancelJobsResponse, error) {
	selectors := 0
	for _, set := range []bool{len(req.JobIds) > 0, req.ArrayId != "", req.GroupId != ""} {
		if set {
			selectors++
		}
	}
	if selectors != 1 {
		return nil, nil, status.Error(codes.InvalidArgument, "set exactly one of job_ids, array_id and group_id")
	}
	if len(req.JobIds) > maxCancelIDs {
		return nil, nil, status.Errorf(codes.InvalidArgument, "at most %d jobs can be cancelled at once (got %d)", maxCancelIDs, len(req.JobIds))
	}

	resp := &pb.CancelJobsResponse{}
	var jobs []string
	add := func(id string, err error) {
		if err == nil {
			jobs = append(jobs, id)
			return
		}
		resp.Failed++
		if len(resp.Failures) < maxCancelFailures {
			resp.Failures = append(resp.Failures, &pb.CancelFailure{JobId: id, Message: status.Convert(err).Message()})
		}
	}

	caller := auth.FromContext(ctx)
	if len(req.JobIds) > 0 {
		seen := make(map[string]bool, len(req.JobIds))
		for _, id := range req.JobIds {
			if seen[id] {
				continue
			}
			seen[id] = true
			job, ok := s.queue.GetJob(id)
			if !ok {
				job = s.finishedLongAgo(id)
			}
			add(id, s.mayCancel(caller, id, job))
		}
		return jobs, resp, nil
	}

	found := false
	for _, job := range s.queue.ListJobs("") {
		if req.ArrayId != "" && job.ArrayID != req.ArrayId || req.GroupId != "" && job.GroupID != req.GroupId {
			continue
		}
		if !s.canView(caller, job.User, job.Account) {
			continue
		}
		found = true
		add(job.ID, s.mayCancel(caller, job.ID, job))
	}
	if !found {
		// The same answer whether it does not exist or the caller may not see it.
		if req.ArrayId != "" {
			return nil, nil, status.Errorf(codes.NotFound, "array %s not found", req.ArrayId)
		}
		return nil, nil, status.Errorf(codes.NotFound, "distributed job %s not found", req.GroupId)
	}
	return jobs, resp, nil
}

// finishedLongAgo returns a finished job that is only on disk, or nil.
func (s *schedulerServer) finishedLongAgo(jobID string) *scheduler.Job {
	if s.store == nil || jobID == "" {
		return nil
	}
	job, err := s.store.GetJob(jobID)
	if err != nil || !scheduler.IsTerminal(job.State) {
		return nil
	}
	return job
}

// cancelOrLog is CancelFor for the scheduler's own decisions, where nobody waits for an answer.
func (s *schedulerServer) cancelOrLog(jobID, reason string) (*scheduler.Job, bool) {
	job, ok, err := s.state.CancelFor(jobID, reason)
	if err != nil {
		logging.Job(jobID).Error("could not cancel", "error", err)
	}
	return job, ok
}

func (s *schedulerServer) CancelJob(ctx context.Context, req *pb.CancelJobRequest) (*pb.CancelJobResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	known, _ := s.queue.GetJob(req.JobId)
	if err := s.mayCancel(auth.FromContext(ctx), req.JobId, known); err != nil {
		return nil, err
	}
	job, ok, err := s.state.Cancel(req.JobId)
	if err != nil {
		return nil, leaderRedirect(s, err)
	}
	if ok {
		s.stopAttempt(job)
		s.appendLog(req.JobId, "INFO", "Job cancelled by user")
	}
	// Also when there was nothing to cancel: the cancel that did it may not be saved.
	if err := s.confirmSaved(ctx, "job "+req.JobId); err != nil {
		return nil, err
	}
	if !ok {
		if job != nil {
			return &pb.CancelJobResponse{JobId: req.JobId, Status: job.State, Message: fmt.Sprintf("Already %s", job.State)}, nil
		}
		return &pb.CancelJobResponse{JobId: req.JobId, Status: "NOT_FOUND", Message: "Job not found"}, nil
	}
	return &pb.CancelJobResponse{JobId: req.JobId, Status: "CANCELLED", Message: "Cancelled"}, nil
}
