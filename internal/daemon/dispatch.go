package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/logging"
	"github.com/deziss/tasch/pkg/scheduler"
)

// errNotRunnable means that a job was cancelled, or its node lost, while its dispatch was being saved.
var errNotRunnable = errors.New("the job should no longer run")

// dispatchJob sends a job whose dispatch has been saved to its worker.
func dispatchJob(srv *schedulerServer, job *scheduler.Job, nodeName string, attempt int64) {
	dispatchStart := time.Now()
	vendor, totalGPUs := nodeGPUInfo(srv, nodeName)

	err := srv.sendJob(job, nodeName, attempt, vendor, totalGPUs)
	if errors.Is(err, errNotRunnable) {
		logging.Job(job.ID).Info("not dispatched", "reason", err)
		return
	}
	if err != nil {
		// Put the job back now rather than waiting for the acknowledgement timeout, so that it goes
		// to a node that can take it.
		logging.Job(job.ID).Warn("could not dispatch, requeueing", "node", nodeName, "error", err)
		srv.appendLog(job.ID, "WARN", fmt.Sprintf("Dispatch to %s failed: %v; requeued", nodeName, err))
		srv.undoDispatch(job.ID, nodeName, attempt, err.Error())
		return
	}

	dispatchDuration.Observe(time.Since(dispatchStart).Seconds())
	if attempt == 1 && !job.SubmitTime.IsZero() {
		// Only the first attempt measures true queue wait; a retry's wait is not the same thing.
		queueWaitDuration.Observe(time.Since(job.SubmitTime).Seconds())
	}
	srv.appendLog(job.ID, "INFO", fmt.Sprintf("Dispatched to node %s", nodeName))
	logging.Job(job.ID).Info("dispatched", "node", nodeName, "attempt", attempt)
}

// sendJob books the job's resources and sends it, if the attempt is still the one that should run.
// It returns errNotRunnable if it is not.
func (s *schedulerServer) sendJob(job *scheduler.Job, nodeName string, attempt int64, vendor string, totalGPUs int) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	current, ok := s.queue.GetJob(job.ID)
	if !ok || current.State != scheduler.StateRunning || current.Attempt != attempt || attempt <= 0 {
		return errNotRunnable
	}

	// What an earlier attempt held may still be booked, if its stop is on its way here.
	s.gpuTracker.Release(job.ID)
	// Track resource allocation and learn which physical GPUs this job may use.
	devices, ok := s.gpuTracker.Allocate(nodeName, job.ID, job.GPUsRequired, job.CPUsRequired, job.MemoryRequiredMB, totalGPUs)
	if !ok {
		// The node filled up between matching and dispatch.
		dispatchFailuresTotal.WithLabelValues("no_free_gpus").Inc()
		return errors.New("no free GPUs")
	}

	envVars := make(map[string]string)
	for k, v := range job.EnvVars {
		envVars[k] = v
	}
	if job.GPUsRequired > 0 {
		setGPUVisibility(envVars, vendor, devices)
	}

	s.dispatchPendingMu.Lock()
	s.dispatchPending[job.ID] = time.Now()
	s.dispatchPendingMu.Unlock()

	if err := s.bus.Send(nodeName, &pb.DispatchMessage{
		JobId: job.ID, Command: job.Command, WalltimeSeconds: int32(job.WalltimeSeconds),
		Action: "execute", EnvVars: envVars, Attempt: attempt,
		CpusRequired: int32(job.CPUsRequired), MemoryRequiredMb: int32(job.MemoryRequiredMB),
	}); err != nil {
		dispatchFailuresTotal.WithLabelValues("undeliverable").Inc()
		return err
	}
	return nil
}

// dispatchNotSaved is why an attempt did not start when it could not be written to disk.
const dispatchNotSaved = "the master could not save the dispatch"

// undoDispatch puts back a job that was not sent, and reports whether it is queued again. It is not
// if it was cancelled or given up in the meantime. The reason is recorded on the attempt.
func (s *schedulerServer) undoDispatch(jobID, nodeName string, attempt int64, reason string) bool {
	_, ok := s.state.RequeueRunning(jobID, attempt, scheduler.AttemptNotStarted, reason)
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.releaseLocked(&scheduler.Job{ID: jobID, WorkerNode: nodeName, Attempt: attempt})
	return ok
}

// stopAttempt frees what an attempt held and tells its worker to stop it. Call it after the job's
// state has changed, with the job as it was when the attempt ran; that order is what keeps a
// dispatch in progress from being sent afterwards.
//
// It does nothing and returns false if that attempt is running after all, because its worker has
// claimed it back.
func (s *schedulerServer) stopAttempt(job *scheduler.Job) bool {
	if job.WorkerNode == "" {
		return true // it was not running
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if !s.releaseLocked(job) {
		return false
	}
	if err := s.bus.Send(job.WorkerNode, &pb.DispatchMessage{
		JobId: job.ID, Action: "cancel", Attempt: job.Attempt,
	}); err != nil {
		// The job may go on running until the worker reconnects; see stopRefusedJobs.
		logging.Job(job.ID).Error("could not deliver cancel", "node", job.WorkerNode, "error", err)
		s.appendLog(job.ID, "WARN", fmt.Sprintf("Cancel could not be delivered to %s: %v", job.WorkerNode, err))
	}
	return true
}

// releaseLocked frees what an attempt that has ended held. Resources are booked by job, so if a
// later attempt runs they are now its own, and stay. It returns false if the attempt has not ended.
// The caller holds sendMu.
func (s *schedulerServer) releaseLocked(job *scheduler.Job) bool {
	current, ok := s.queue.GetJob(job.ID)
	if ok && current.State == scheduler.StateRunning {
		return current.Attempt != job.Attempt
	}
	s.gpuTracker.Release(job.ID)
	s.dispatchPendingMu.Lock()
	delete(s.dispatchPending, job.ID)
	s.dispatchPendingMu.Unlock()
	return true
}

// failLostJobs fails the jobs a worker was running when it left the cluster.
func (s *schedulerServer) failLostJobs(jobs []*scheduler.Job) {
	defer s.persist.Together()()
	for _, job := range jobs {
		// By now the job may have ended, be waiting for a retry, or run on another worker.
		if !s.queue.FailAttempt(job.ID, job.Attempt, scheduler.LostWithWorker) {
			continue
		}
		s.stopAttempt(job) // in case the worker is only cut off from gossip
		if job.GroupID != "" {
			if group, ok := s.queue.GetGroup(job.GroupID); ok && group.State == "RUNNING" {
				s.queue.SetGroupState(job.GroupID, "FAILED")
			}
		}
	}
}

// nodeGPUInfo reads a node's advertised GPU vendor and physical GPU count from its ClassAd.
func nodeGPUInfo(srv *schedulerServer, nodeName string) (vendor string, totalGPUs int) {
	for _, member := range srv.clusterMembers() {
		if !strings.EqualFold(member.Name, nodeName) || len(member.Meta) == 0 {
			continue
		}
		var ad map[string]interface{}
		if json.Unmarshal(member.Meta, &ad) == nil {
			if v, ok := ad["gpu_vendor"].(string); ok {
				vendor = v
			}
			if c, ok := ad["gpu_count"].(float64); ok {
				totalGPUs = int(c)
			}
		}
		return vendor, totalGPUs
	}
	return "", 0
}

// setGPUVisibility pins the job to the physical GPU indices it was allocated, using the
// selector variable its vendor understands.
//
// The indices come from the tracker, not from a 0..N-1 range: two single-GPU jobs on the same
// node must see different devices, or they land on GPU 0 together and OOM each other while the
// rest of the node sits idle.
//
// A value the submitter set explicitly always wins, so an operator can still override pinning.
func setGPUVisibility(envVars map[string]string, vendor string, devices []int) {
	if len(devices) == 0 {
		return
	}

	ids := make([]string, len(devices))
	for i, d := range devices {
		ids[i] = strconv.Itoa(d)
	}
	list := strings.Join(ids, ",")

	setIfAbsent := func(key, value string) {
		if _, exists := envVars[key]; !exists {
			envVars[key] = value
		}
	}

	switch vendor {
	case "intel":
		selector := "level_zero:" + list
		setIfAbsent("ONEAPI_DEVICE_SELECTOR", selector)
		setIfAbsent("SYCL_DEVICE_FILTER", selector)
	case "apple":
		setIfAbsent("METAL_DEVICE_INDEX", list)
	case "amd":
		setIfAbsent("HIP_VISIBLE_DEVICES", list)
	default:
		setIfAbsent("CUDA_VISIBLE_DEVICES", list)
	}
}
