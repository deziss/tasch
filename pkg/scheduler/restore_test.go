package scheduler

import (
	"testing"
	"time"
)

func savedJob(id, state string) *Job {
	job := newJob(id)
	job.State = state
	return job
}

func TestRestoreLoadsJobsInTheirSavedState(t *testing.T) {
	gs := NewGlobalScheduler()
	gs.MaxQueueSize = 1 // lowered since these jobs were accepted
	gs.OnJobChange = func(job *Job) { t.Errorf("restoring %s was reported as a change", job.ID) }

	retry := savedJob("retry", StateQueued)
	retry.NotBefore = time.Now().Add(time.Hour)
	child := savedJob("child", StateQueued)
	child.DependsOn = []string{"failed"}
	running := savedJob("running", StateRunning)
	running.WorkerNode, running.Attempt = "node-1", 4
	urgent := savedJob("urgent", StateQueued)
	urgent.Priority = 1

	gs.Restore([]*Job{
		savedJob("queued", StateQueued), retry, child, running, urgent,
		savedJob("done", StateCompleted), savedJob("failed", StateFailed), savedJob("cancelled", StateCancelled),
	})

	if got := gs.QueueLen(); got != 4 {
		t.Errorf("queue length = %d, want the 4 queued jobs despite the lower limit", got)
	}
	for id, state := range map[string]string{
		"queued": StateQueued, "retry": StateQueued, "child": StateQueued, "urgent": StateQueued,
		"running": StateRunning, "done": StateCompleted, "failed": StateFailed, "cancelled": StateCancelled,
	} {
		if job, ok := gs.GetJob(id); !ok || job.State != state {
			t.Errorf("%s restored as %+v, want %s", id, job, state)
		}
	}
	if job, _ := gs.GetJob("running"); job != nil && (job.WorkerNode != "node-1" || job.Attempt != 4) {
		t.Errorf("running job lost where it runs: %+v", job)
	}
	if head := gs.PeekRunnable(); head == nil || head.ID != "urgent" {
		t.Errorf("PeekRunnable = %v, want urgent", head)
	}
	if eligible, _ := gs.Eligibility("retry"); eligible != EligibleWaiting {
		t.Errorf("the retry stopped waiting: %v", eligible)
	}
	// The parent's failure must survive, or the child runs on input that was never produced.
	if eligible, _ := gs.Eligibility("child"); eligible != EligibleDoomed {
		t.Errorf("child of a failed job: eligibility = %v, want doomed", eligible)
	}

	// The heap must be sound, not just the right length.
	for _, id := range []string{"queued", "child", "retry", "urgent"} {
		if gs.RemoveByID(id) == nil {
			t.Errorf("%s could not be taken from the queue", id)
		}
	}
	if got := gs.QueueLen(); got != 0 {
		t.Errorf("queue length = %d after removing every job, want 0", got)
	}
}

func TestPruneKeepsWhatAQueuedJobDependsOn(t *testing.T) {
	gs := NewGlobalScheduler()
	child := savedJob("child", StateQueued)
	child.DependsOn = []string{"failed", "done"}
	running := savedJob("running", StateRunning)
	running.DependsOn = []string{"released"}
	gs.Restore([]*Job{
		child, running,
		savedJob("failed", StateFailed), savedJob("done", StateCompleted),
		savedJob("released", StateCompleted), savedJob("unrelated", StateCompleted),
	})

	if got := gs.PruneTerminal(0); got != 2 {
		t.Errorf("pruned %d jobs, want released and unrelated", got)
	}
	for id, want := range map[string]bool{"failed": true, "done": true, "released": false, "unrelated": false} {
		if _, ok := gs.GetJob(id); ok != want {
			t.Errorf("%s still tracked = %v, want %v", id, ok, want)
		}
	}
	if eligible, _ := gs.Eligibility("child"); eligible != EligibleDoomed {
		t.Errorf("pruning released a job whose dependency failed: %v", eligible)
	}

	// Once nothing waits on them they go like any other.
	gs.Cancel("child")
	gs.PruneTerminal(0)
	if _, ok := gs.GetJob("failed"); ok {
		t.Error("a dependency was kept after the job that needed it was gone")
	}
}
