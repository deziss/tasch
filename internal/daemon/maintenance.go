package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/deziss/tasch/internal/logging"
	"github.com/deziss/tasch/pkg/scheduler"
)

// fairshareInterval is how often usage decays and queued jobs are reprioritised.
const fairshareInterval = 60 * time.Second

// maintenanceLoop periodically reconciles resource accounting and releases memory that would
// otherwise grow for the lifetime of the process.
func maintenanceLoop(ctx context.Context, srv *schedulerServer) {
	const (
		interval       = 60 * time.Second
		terminalMaxAge = 30 * time.Minute
	)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			// Maintenance mutates replicated state, so only the leader performs it.
			if !srv.state.IsLeader() {
				continue
			}
			srv.expireReservations()

			running := srv.queue.RunningJobs()
			dropped, rebooked := srv.gpuTracker.Reconcile(running, func(node string) int {
				_, total := nodeGPUInfo(srv, node)
				return total
			})
			if dropped > 0 || rebooked > 0 {
				reconcileCorrectionsTotal.WithLabelValues("dropped").Add(float64(dropped))
				reconcileCorrectionsTotal.WithLabelValues("rebooked").Add(float64(rebooked))
				slog.Info("resource accounting corrected", "dropped", dropped, "rebooked", rebooked)
			}

			// What is pruned is read from the database afterwards, so it has to be there.
			if srv.persist.Err() != nil || !srv.dispatchesSaved() {
				continue
			}
			if pruned, err := srv.state.PruneTerminal(terminalMaxAge); err == nil && pruned > 0 {
				srv.pruneLogs()
				slog.Info("released finished jobs from memory", "count", pruned)
			}
		case <-ctx.Done():
			return
		}
	}
}

func walltimeEnforcer(ctx context.Context, srv *schedulerServer) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			for _, job := range srv.queue.RunningJobs() {
				if job.WalltimeSeconds <= 0 {
					continue
				}
				if time.Now().After(job.StartTime.Add(time.Duration(job.WalltimeSeconds) * time.Second)) {
					stopped, ok := srv.cancelOrLog(job.ID, fmt.Sprintf("exceeded its walltime of %d s", job.WalltimeSeconds))
					if !ok {
						continue // it has just ended, or could not be cancelled
					}
					logging.Job(job.ID).Warn("walltime exceeded, killing", "walltime_seconds", job.WalltimeSeconds)
					walltimeKillsTotal.Inc()
					srv.stopAttempt(stopped)
					srv.appendLog(job.ID, "WARN", fmt.Sprintf("Walltime exceeded (%ds)", job.WalltimeSeconds))
				}
			}
		case <-ctx.Done():
			return
		}
	}
}

func dispatchTimeoutEnforcer(ctx context.Context, srv *schedulerServer) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			now := time.Now()
			var timedOutJobs []string
			srv.dispatchPendingMu.Lock()
			for jobID, dispatchedAt := range srv.dispatchPending {
				if now.Sub(dispatchedAt) > 10*time.Second {
					timedOutJobs = append(timedOutJobs, jobID)
				}
			}
			for _, jobID := range timedOutJobs {
				delete(srv.dispatchPending, jobID)
			}
			srv.dispatchPendingMu.Unlock()

			for _, jobID := range timedOutJobs {
				job, ok := srv.queue.GetJob(jobID)
				if !ok || job.State != scheduler.StateRunning {
					continue
				}
				logging.Job(jobID).Warn("dispatch was never acknowledged, re-queueing")
				srv.appendLog(jobID, "WARN", "Dispatch handshake timed out, re-queueing")
				if _, requeued := srv.state.RequeueRunning(jobID, job.Attempt, scheduler.AttemptNotStarted,
					"the worker never confirmed that it started"); requeued {
					// It may have arrived after all, so the worker is told to stop it.
					srv.stopAttempt(job)
				}
			}
		case <-ctx.Done():
			return
		}
	}
}
