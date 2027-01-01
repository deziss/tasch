package daemon

import (
	"context"
	"sync"
	"time"

	pb "github.com/deziss/tasch/api/v1"
)

// jobRuns is what a worker is executing, by job and attempt.
//
// Two attempts of one job can be here at once: the master stops the first and sends the second
// while the first is still ending. Each must be cancelled and cleaned up without the other.
type jobRuns struct {
	mu   sync.Mutex
	jobs map[string]map[int64]jobRun
}

type jobRun struct {
	cancel  context.CancelFunc
	started time.Time
}

func newJobRuns() *jobRuns { return &jobRuns{jobs: make(map[string]map[int64]jobRun)} }

// begin registers an attempt and returns the context to run it in. It refuses an attempt if that one
// or a later one is already here, so that a dispatch delivered twice does not run twice.
//
// The attempt can be cancelled from here on, also while it waits for a free slot.
func (r *jobRuns) begin(parent context.Context, jobID string, attempt int64) (context.Context, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for running := range r.jobs[jobID] {
		if running >= attempt {
			return nil, false
		}
	}
	if r.jobs[jobID] == nil {
		r.jobs[jobID] = make(map[int64]jobRun)
	}
	ctx, cancel := context.WithCancel(parent)
	r.jobs[jobID][attempt] = jobRun{cancel: cancel, started: time.Now()}
	return ctx, true
}

// cancel stops an attempt, or all attempts of the job if attempt is 0. It reports whether there was one.
func (r *jobRuns) cancel(jobID string, attempt int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	found := false
	for running, run := range r.jobs[jobID] {
		if attempt == 0 || running == attempt {
			run.cancel()
			found = true
		}
	}
	return found
}

// end removes an attempt once it has finished and its result is reported.
func (r *jobRuns) end(jobID string, attempt int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run, ok := r.jobs[jobID][attempt]; ok {
		run.cancel()
		delete(r.jobs[jobID], attempt)
	}
	if len(r.jobs[jobID]) == 0 {
		delete(r.jobs, jobID)
	}
}

// snapshot describes the latest attempt of each job, for the master to reconcile against.
func (r *jobRuns) snapshot() []*pb.RunningJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*pb.RunningJob, 0, len(r.jobs))
	for jobID, attempts := range r.jobs {
		latest := &pb.RunningJob{JobId: jobID, Attempt: -1}
		for attempt, run := range attempts {
			if attempt > latest.Attempt {
				latest.Attempt, latest.StartTime = attempt, run.started.Unix()
			}
		}
		out = append(out, latest)
	}
	return out
}
