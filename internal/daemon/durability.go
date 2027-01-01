package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// saveTimeout is how long a request waits for the disk. It is shorter than the worker's own
// deadline for reporting a result, so that the worker hears why instead of giving up first.
const saveTimeout = 8 * time.Second

// confirmSaved is called before answering a request that changed something, or that reports a change
// made by an earlier one. what names the job, so that a user who gets an error can look it up.
func (s *schedulerServer) confirmSaved(ctx context.Context, what string) error {
	ctx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	if err := s.persist.Saved(ctx); err != nil {
		return status.Errorf(codes.Unavailable,
			"%s: the change could not be confirmed as saved, so its outcome is unknown; check before repeating it: %v", what, err)
	}
	return nil
}

// dispatchesSaved reports whether the dispatches just decided are on disk. Only then may they be
// sent: a crash would otherwise forget them and give another worker the same attempt number.
func (s *schedulerServer) dispatchesSaved() bool {
	ctx, cancel := context.WithTimeout(s.ctx, saveTimeout)
	defer cancel()
	if err := s.persist.Saved(ctx); err != nil {
		slog.Error("could not save a dispatch; putting the job back in the queue", "error", err)
		return false
	}
	return true
}

// readiness reports whether this master can take work, and why not.
func (s *schedulerServer) readiness() (bool, string) {
	if len(s.clusterMembers()) == 0 {
		return false, "no cluster members"
	}
	if err := s.persist.Err(); err != nil {
		return false, fmt.Sprintf("cannot save changes: %v", err)
	}
	return true, ""
}

// saveWithMetrics is how the master's writer reaches the database.
func saveWithMetrics(db *store.Store) func(*store.Changes) error {
	return func(c *store.Changes) error {
		dbWriteQueueDepth.Set(float64(len(c.Jobs) + len(c.Groups) + len(c.DeadLetters)))
		err := db.SaveChanges(c)
		if err != nil {
			dbWriteErrorsTotal.Inc()
			slog.Error("could not save changes; not accepting or dispatching work until this succeeds", "error", err)
			return err
		}
		dbWriteQueueDepth.Set(0)
		return nil
	}
}

// restoreJobs loads the saved jobs into the queue and returns the IDs of those that were running.
//
// Finished jobs are loaded only if a queued job depends on them. Without them the dependency would
// be unknown, which counts as satisfied, and a job meant to follow a success would follow a failure.
func restoreJobs(queue *scheduler.GlobalScheduler, saved []*scheduler.Job) (running []string) {
	needed := make(map[string]bool)
	for _, job := range saved {
		if job.State == scheduler.StateQueued {
			for _, id := range job.DependsOn {
				needed[id] = true
			}
		}
	}
	var load []*scheduler.Job
	queued := 0
	for _, job := range saved {
		switch {
		case job.State == scheduler.StateQueued:
			queued++
		case job.State == scheduler.StateRunning:
			// Do not fail it. Its worker is very likely still executing it, and will claim it when
			// it reconnects. reapUnclaimedJobs deals with whatever nobody claims.
			running = append(running, job.ID)
		case !needed[job.ID]:
			continue
		}
		load = append(load, job)
	}
	queue.Restore(load)
	if queued > 0 {
		slog.Info("restored queued jobs from disk", "count", queued)
	}
	if len(running) > 0 {
		slog.Warn("jobs were running when the master stopped; waiting for their workers to reconnect and claim them",
			"count", len(running), "grace_period", adoptionGracePeriod)
	}
	return running
}
