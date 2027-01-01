package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/logging"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// adoptionGracePeriod is how long a restarted master waits for workers to reconnect and claim
// the jobs they are still running before declaring those jobs lost.
//
// It is a variable rather than a constant only so tests can shorten it: waiting the real ninety
// seconds to assert what the reaper does made the suite slower than everything else in it
// combined.
var adoptionGracePeriod = 90 * time.Second

// isUserError reports whether an error came from the job itself rather than the node running
// it. These must not count against a node's circuit breaker.
func isUserError(errMsg string) bool {
	return strings.HasPrefix(errMsg, "exit status") ||
		errMsg == "cancelled" ||
		strings.Contains(errMsg, "walltime exceeded") ||
		// A job killed for exceeding the memory it reserved is the job's own doing. Counting it
		// against the node let a user with memory-hungry work take a worker out of service:
		// three such jobs in a row tripped the breaker on a machine that was working perfectly.
		strings.Contains(errMsg, "out of memory: exceeded")
}

// isRetryable reports whether a failed job should be re-run.
//
// Deliberate stops are never retried: a cancelled job must stay cancelled, and a job killed
// for exceeding its walltime will simply exceed it again.
func isRetryable(job *scheduler.Job, errMsg string) bool {
	if job.State == scheduler.StateCancelled {
		return false
	}
	if errMsg == "cancelled" || strings.Contains(errMsg, "walltime exceeded") {
		return false
	}
	// A job killed for exceeding its own memory reservation will exceed it again: the
	// reservation is unchanged, so retrying spends three attempts reaching the same outcome and
	// occupies a node each time.
	if strings.Contains(errMsg, "out of memory: exceeded") {
		return false
	}
	return true
}

// adoptReportedJobs reconciles the master against what a worker says it is executing.
//
// Each claimed job is restored to RUNNING on that node and its resources re-booked, so the
// scheduler stops treating the node as idle. A job the master has since cancelled is not
// adopted; see stopRefusedJobs.
func (s *schedulerServer) adoptReportedJobs(nodeName string, running []*pb.RunningJob) {
	if len(running) == 0 {
		return
	}

	adopted, rejected := 0, 0
	for _, claim := range running {
		if claim.GetJobId() == "" {
			continue
		}
		var startTime time.Time
		// A time far off cannot be right, and one beyond the year 9999 cannot even be saved, which
		// would block every other change too.
		if t := time.Unix(claim.GetStartTime(), 0); claim.GetStartTime() > 0 && t.Before(time.Now().Add(time.Hour)) {
			startTime = t
		}

		if !s.state.AdoptRunning(claim.JobId, nodeName, claim.Attempt, startTime) {
			rejected++ // stopRefusedJobs deals with it once the worker can be reached
			continue
		}

		job, ok := s.queue.GetJob(claim.JobId)
		if !ok {
			continue
		}
		_, totalGPUs := nodeGPUInfo(s, nodeName)
		if _, booked := s.gpuTracker.Allocate(nodeName, job.ID, job.GPUsRequired, job.CPUsRequired, job.MemoryRequiredMB, totalGPUs); !booked {
			logging.Job(job.ID).Warn("could not re-book resources for an adopted job", "node", nodeName)
		}
		s.adoptedMu.Lock()
		s.adopted[job.ID] = true
		s.adoptedMu.Unlock()

		s.appendLog(job.ID, "INFO", fmt.Sprintf("Reclaimed by master after reconnect on %s", nodeName))
		adopted++
	}

	if adopted > 0 || rejected > 0 {
		slog.Info("reconciled worker jobs", "node", nodeName, "adopted", adopted, "rejected", rejected)
	}
}

// stopRefusedJobs tells a worker to stop what it claims to run but should not, rather than leaving
// an orphan that uses the node indefinitely.
//
// It is called once the worker's stream can carry messages. Besides the claims that were refused,
// that covers jobs which ended just after they were adopted, when a cancel could not reach the worker.
func (s *schedulerServer) stopRefusedJobs(nodeName string, claims []*pb.RunningJob) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	for _, claim := range claims {
		job, ok := s.queue.GetJob(claim.GetJobId())
		if ok && job.State == scheduler.StateRunning && job.Attempt == claim.Attempt && canonicalNode(job.WorkerNode) == nodeName {
			continue
		}
		// A master that has just taken over may not have caught up, and must not stop a job because
		// it has yet to hear of it.
		if s.raftNode != nil && (!ok || (job.Attempt <= claim.GetAttempt() && !scheduler.IsTerminal(job.State))) {
			continue
		}
		logging.Job(claim.GetJobId()).Warn("worker reported a job the master no longer owns; cancelling", "node", nodeName)
		if err := s.bus.Send(nodeName, &pb.DispatchMessage{
			JobId: claim.GetJobId(), Action: "cancel", Attempt: claim.GetAttempt(),
		}); err != nil {
			logging.Job(claim.GetJobId()).Error("could not cancel an unrecognised job", "node", nodeName, "error", err)
		}
	}
}

// reapUnclaimedJobs fails jobs left RUNNING by a restart that no worker has claimed.
//
// Workers reconnect within seconds, so anything still unclaimed after the grace period really is
// gone — its worker died with the master, or was decommissioned while the master was down.
func reapUnclaimedJobs(srv *schedulerServer, orphaned []string) {
	if len(orphaned) == 0 {
		return
	}

	timer := time.NewTimer(adoptionGracePeriod)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-srv.ctx.Done():
		return
	}

	reaped := 0
	for _, jobID := range orphaned {
		job, ok := srv.queue.GetJob(jobID)
		if !ok || job.State != scheduler.StateRunning {
			continue
		}

		// Adoption, not connectivity, is the test. A worker that reconnected and did not claim
		// the job is telling us it is not running it; checking only whether the node was
		// reachable left such jobs RUNNING forever, holding resources and never reporting.
		srv.adoptedMu.Lock()
		claimed := srv.adopted[jobID]
		srv.adoptedMu.Unlock()
		if claimed {
			continue
		}

		// A gang's ranks start together or not at all, and restoreGroups has given up this gang.
		if job.AwaitingStart && job.GroupID == "" && srv.raftNode == nil {
			srv.state.RequeueRunning(jobID, job.Attempt, scheduler.AttemptNotStarted, "the master restarted before a worker started it")
			srv.stopAttempt(job)
			srv.appendLog(jobID, "WARN", "The master restarted before a worker started this job; requeued")
			continue
		}

		srv.state.Complete(jobID, false, "", scheduler.LostInRestart)
		srv.stopAttempt(job)
		srv.appendLog(jobID, "ERROR", "No worker claimed this job after the master restarted")
		reaped++
	}
	if reaped > 0 {
		slog.Warn("failed jobs whose workers never reconnected", "count", reaped)
	}
}

// AcknowledgeStart records that a worker has begun a job, disarming the dispatch-timeout
// re-queue for it.
//
// This is authenticated and authorized like every other RPC, and the worker no longer has to
// know the master's metrics port to reach it.
func (s *schedulerServer) AcknowledgeStart(ctx context.Context, req *pb.AcknowledgeStartRequest) (*pb.AcknowledgeStartResponse, error) {
	if req.JobId == "" {
		return nil, status.Error(codes.InvalidArgument, "job_id is required")
	}

	s.dispatchPendingMu.Lock()
	_, pending := s.dispatchPending[req.JobId]
	if pending {
		delete(s.dispatchPending, req.JobId)
	}
	s.dispatchPendingMu.Unlock()

	// The flag is not replicated, so with several masters it would be out of date on the others.
	if s.raftNode == nil {
		s.queue.ConfirmStart(req.JobId, req.Attempt)
	}

	if pending {
		logging.Job(req.JobId).Debug("start acknowledged", "worker", req.WorkerNode, "attempt", req.Attempt)
	}
	// Report success either way: a job that already reported its result, or was cancelled, has
	// no pending entry left, and that is not the worker's problem to retry.
	return &pb.AcknowledgeStartResponse{Acknowledged: true}, nil
}

// WatchDispatch streams the dispatches addressed to one node.
//
// Each worker gets only its own work. The bus this replaces published every job to every
// subscriber and relied on the worker to discard what was not for it, so the dispatch socket
// handed every job's command and environment variables — API tokens included — to anything
// that could connect to it.
func (s *schedulerServer) WatchDispatch(req *pb.WatchDispatchRequest, stream pb.SchedulerService_WatchDispatchServer) error {
	nodeName := canonicalNode(req.NodeName)
	if nodeName == "" {
		return status.Error(codes.InvalidArgument, "node_name is required")
	}

	// Adopt whatever this worker says it is running before sending it anything new. After a
	// master restart this is the only way to learn that a job survived, and it must happen
	// before the scheduler can hand the node more work on top of it.
	s.adoptReportedJobs(nodeName, req.RunningJobs)

	queue, unsubscribe := s.bus.Subscribe(nodeName)
	defer unsubscribe()
	s.stopRefusedJobs(nodeName, req.RunningJobs)

	slog.Info("worker dispatch stream connected", "node", nodeName)
	defer slog.Info("worker dispatch stream disconnected", "node", nodeName)

	for {
		select {
		case msg, ok := <-queue:
			if !ok {
				return nil // the master is shutting down
			}
			if err := stream.Send(msg); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-s.ctx.Done():
			return nil
		}
	}
}

func (s *schedulerServer) ReportResult(ctx context.Context, req *pb.ReportResultRequest) (*pb.ReportResultResponse, error) {
	s.recordResult(req)
	// Also when the result was ignored: the job may have ended through an earlier report, whose
	// save failed. The worker keeps reporting until this succeeds.
	if err := s.confirmSaved(ctx, "job "+req.JobId); err != nil {
		return nil, err
	}
	return &pb.ReportResultResponse{Acknowledged: true}, nil
}

// recordResult applies a worker's result. The result and everything that follows from it, such as a
// retry or the end of a gang, are saved together.
func (s *schedulerServer) recordResult(req *pb.ReportResultRequest) {
	defer s.persist.Together()()

	// Look the job up before recording anything: a result from a superseded dispatch must not
	// change state at all.
	job, ok := s.queue.GetJob(req.JobId)
	if !ok {
		return
	}

	// Fencing check. A worker that lost its acknowledgement keeps running the job while the
	// master re-dispatches it elsewhere; when the first worker eventually reports, its result
	// is for an attempt that no longer owns the job. Acting on it released the *current*
	// node's allocation and overwrote the live result.
	//
	// A result with no attempt is treated as superseded too. It was once accepted for workers
	// predating the field, which let any caller skip this check by leaving it out.
	if req.Attempt < job.Attempt {
		staleResultsTotal.Inc()
		logging.Job(req.JobId).Warn("ignoring stale result from a superseded dispatch",
			"reported_attempt", req.Attempt, "current_attempt", job.Attempt)
		return
	}

	// A result for a job that is no longer RUNNING belongs to a dispatch that has already been
	// superseded — by a requeue after preemption or a lost worker, or by a cancel. The attempt
	// fence above does not catch it: a requeue leaves the attempt unchanged, so the numbers
	// still match. Applying it would overwrite the requeue and turn a job that was only
	// delayed into a failed one, which is exactly what preemption promised not to do.
	if job.State != scheduler.StateRunning {
		staleResultsTotal.Inc()
		logging.Job(req.JobId).Info("ignoring a result for a job that is no longer running",
			"state", job.State, "worker", req.WorkerNode)
		return
	}

	// The job reported in, so it is no longer awaiting a start handshake. Without this the
	// entry leaked for any job that finished before its acknowledgement was processed.
	s.dispatchPendingMu.Lock()
	delete(s.dispatchPending, req.JobId)
	s.dispatchPendingMu.Unlock()

	// Read before the change below, which clears the start time of a job that is retried.
	dur := time.Since(job.StartTime).Seconds()

	// A cancellation or a walltime kill is a deliberate stop, not a transient failure: retrying
	// it re-runs a job the user explicitly killed, and in the walltime case burns the whole
	// limit again on each attempt.
	retry := !req.Success && job.GroupID == "" && job.RetryCount < job.MaxRetries && isRetryable(job, req.Error)
	retryNumber := job.RetryCount + 1
	backoff := time.Duration(retryNumber*retryNumber*10) * time.Second
	if retry {
		// One step, so that the job is never saved or seen as FAILED while it waits: that would
		// fail the jobs depending on it, and a restart would forget the retry.
		if _, ok := s.state.Retry(req.JobId, req.Attempt, time.Now().Add(backoff), req.Output, req.Error); !ok {
			logging.Job(req.JobId).Warn("the job changed while its result was being recorded; not retrying")
			return
		}
	} else {
		s.state.Complete(req.JobId, req.Success, req.Output, req.Error)

		// Re-read so the state below reflects the completion just recorded.
		if updated, stillThere := s.queue.GetJob(req.JobId); stillThere {
			job = updated
		}
	}

	// Release resource allocation. Release is keyed by job ID and idempotent, so the several
	// paths that can end a job cannot compound.
	s.gpuTracker.Release(job.ID)

	// Circuit breaker tracking. A failure the job itself caused says nothing about the node's
	// health, so it must not count toward blocking that node.
	if req.Success {
		s.cb.RecordSuccess(req.WorkerNode)
	} else if !isUserError(req.Error) {
		s.cb.RecordFailure(req.WorkerNode, req.JobId)
	}

	// Fairshare usage recording
	if dur > 0 {
		// Bill by what the job held, not just how long it ran.
		s.fairshare.RecordUsage(job.User, dur, job.CPUsRequired, job.GPUsRequired, job.MemoryRequiredMB)
	}

	if retry {
		s.appendLog(req.JobId, "WARN", fmt.Sprintf("Retry %d/%d in %s: %s", retryNumber, job.MaxRetries, backoff, truncate(req.Error, 200)))
		retriesTotal.Inc()
		logging.Job(req.JobId).Warn("scheduling retry",
			"attempt", retryNumber, "max_retries", job.MaxRetries, "backoff", backoff, "error", req.Error)
		return
	}

	// Dead letter queue for exhausted retries
	if !req.Success && job.RetryCount >= job.MaxRetries && job.MaxRetries > 0 {
		deadLettersTotal.Inc()
		s.persist.DeadLetter(job)
		s.appendLog(req.JobId, "ERROR", fmt.Sprintf("All %d retries exhausted, moved to dead letter queue", job.MaxRetries))
	}

	// Group completion
	if job.GroupID != "" {
		s.handleGroupCompletion(job.GroupID, req.JobId, req.Success)
	}

	resultStatus := "COMPLETED"
	if !req.Success {
		resultStatus = "FAILED"
	}
	jobsCompletedTotal.WithLabelValues(job.User, resultStatus).Inc()
	if dur > 0 {
		jobDuration.WithLabelValues(job.User, resultStatus).Observe(dur)
	}

	s.appendLog(req.JobId, "INFO", fmt.Sprintf("Job %s on worker %s | Output: %s", resultStatus, req.WorkerNode, truncate(req.Output, 200)))
	if req.Error != "" {
		s.appendLog(req.JobId, "ERROR", req.Error)
	}
	logging.Job(req.JobId).Info("result recorded", "status", resultStatus, "worker", req.WorkerNode, "duration_seconds", dur)
}
