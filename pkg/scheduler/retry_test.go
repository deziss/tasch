package scheduler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// runningJob queues a job and dispatches it, as the master does, returning its attempt.
func runningJob(t *testing.T, gs *GlobalScheduler, job *Job) int64 {
	t.Helper()
	if err := gs.Enqueue(job); err != nil {
		t.Fatalf("enqueue %s: %v", job.ID, err)
	}
	if gs.RemoveByID(job.ID) == nil {
		t.Fatalf("%s was not in the queue", job.ID)
	}
	attempt, ok := gs.MarkRunning(job.ID, "node-1")
	if !ok {
		t.Fatalf("could not start %s", job.ID)
	}
	return attempt
}

// retryingJob returns a scheduler whose one job failed once and waits until notBefore.
func retryingJob(t *testing.T, notBefore time.Time) *GlobalScheduler {
	t.Helper()
	gs := NewGlobalScheduler()
	job := newJob("j")
	job.MaxRetries = 3
	attempt := runningJob(t, gs, job)
	if _, ok := gs.Retry("j", attempt, notBefore, "partial output", "exit 1"); !ok {
		t.Fatal("Retry refused a running job")
	}
	return gs
}

func anyJob(*Job) bool { return true }

func TestRetryPutsTheJobBackInOneStep(t *testing.T) {
	gs := NewGlobalScheduler()
	job := newJob("j")
	job.MaxRetries = 3
	attempt := runningJob(t, gs, job)

	var seen []*Job
	gs.OnJobChange = func(j *Job) { seen = append(seen, j) }
	at := time.Now().Add(time.Hour)
	got, ok := gs.Retry("j", attempt, at, "partial output", "exit 1")
	if !ok {
		t.Fatal("Retry refused a running job")
	}

	stored, _ := gs.GetJob("j")
	// One report, already QUEUED with its retry time: no FAILED state for a crash to preserve.
	if len(seen) != 1 {
		t.Fatalf("hook ran %d times, want once", len(seen))
	}
	for name, j := range map[string]*Job{"returned": got, "stored": stored, "saved": seen[0]} {
		if j.State != StateQueued || j.RetryCount != 1 || !j.NotBefore.Equal(at) {
			t.Errorf("%s job: state %s, retries %d, not before %v", name, j.State, j.RetryCount, j.NotBefore)
		}
		if j.WorkerNode != "" || !j.StartTime.IsZero() || !j.EndTime.IsZero() {
			t.Errorf("%s job still describes the failed run: %+v", name, j)
		}
		if j.Output != "partial output" || j.Error != "exit 1" {
			t.Errorf("%s job lost why it failed: output %q, error %q", name, j.Output, j.Error)
		}
		if j.Attempt != attempt {
			t.Errorf("%s job: attempt %d, want %d until it is dispatched again", name, j.Attempt, attempt)
		}
	}
	if gs.QueueLen() != 1 {
		t.Errorf("queue length = %d, want 1", gs.QueueLen())
	}
}

func TestRetryRefusesAnythingButTheCurrentAttempt(t *testing.T) {
	gs := NewGlobalScheduler()
	attempt := runningJob(t, gs, newJob("j"))

	if _, ok := gs.Retry("missing", 1, time.Now(), "", ""); ok {
		t.Error("retried an unknown job")
	}
	if _, ok := gs.Retry("j", attempt-1, time.Now(), "", ""); ok {
		t.Error("a superseded attempt retried the job")
	}
	if _, ok := gs.Retry("j", attempt, time.Now(), "", ""); !ok {
		t.Fatal("the current attempt was refused")
	}
	// The worker reports again because it never saw the acknowledgement.
	if _, ok := gs.Retry("j", attempt, time.Now(), "", ""); ok {
		t.Error("a duplicate report retried the job twice")
	}
	if job, _ := gs.GetJob("j"); job.RetryCount != 1 || gs.QueueLen() != 1 {
		t.Errorf("retries %d, queue length %d, want 1 and 1", job.RetryCount, gs.QueueLen())
	}

	cancelled := runningJob(t, gs, newJob("c"))
	gs.Cancel("c")
	if _, ok := gs.Retry("c", cancelled, time.Now(), "", ""); ok {
		t.Error("a retry brought back a cancelled job")
	}
}

func TestWaitingRetryIsNotRunnable(t *testing.T) {
	gs := retryingJob(t, time.Now().Add(11500*time.Millisecond))

	if head := gs.PeekRunnable(); head != nil {
		t.Errorf("PeekRunnable returned %s before its retry time", head.ID)
	}
	if found := gs.FindQueued(anyJob); found != nil {
		t.Errorf("FindQueued returned %s before its retry time", found.ID)
	}
	eligible, reason := gs.Eligibility("j")
	if eligible != EligibleWaiting || reason != "retry 1 of 3 in 12s" {
		t.Errorf("eligibility = %v, %q", eligible, reason)
	}

	// It must not hold up what is behind it.
	if err := gs.Enqueue(newJob("other")); err != nil {
		t.Fatal(err)
	}
	if head := gs.PeekRunnable(); head == nil || head.ID != "other" {
		t.Errorf("PeekRunnable = %v, want other", head)
	}
}

func TestRetryRunsOnceItsTimeHasCome(t *testing.T) {
	gs := retryingJob(t, time.Now().Add(-time.Second))

	if head := gs.PeekRunnable(); head == nil || head.ID != "j" {
		t.Fatalf("PeekRunnable = %v, want j", head)
	}
	if found := gs.FindQueued(anyJob); found == nil || found.ID != "j" {
		t.Errorf("FindQueued = %v, want j", found)
	}

	gs.RemoveByID("j")
	attempt, ok := gs.MarkRunning("j", "node-2")
	if !ok || attempt != 2 {
		t.Fatalf("attempt = %d, %v, want 2", attempt, ok)
	}
	job, _ := gs.GetJob("j")
	if !job.NotBefore.IsZero() || job.Output != "" || job.Error != "" || !job.EndTime.IsZero() {
		t.Errorf("the new run still carries the failed one: %+v", job)
	}
}

// TestDependantsWaitThroughARetry is the reason Retry is one step: while the parent showed FAILED
// between its failure and its requeue, an afterok child was failed as unreachable.
func TestDependantsWaitThroughARetry(t *testing.T) {
	gs := retryingJob(t, time.Now().Add(time.Hour))
	for id, mode := range map[string]string{"ok": DependAfterOK, "notok": DependAfterNotOK} {
		child := newJob(id)
		child.DependsOn, child.DependencyMode = []string{"j"}, mode
		if err := gs.Enqueue(child); err != nil {
			t.Fatal(err)
		}
		if eligible, reason := gs.Eligibility(id); eligible != EligibleWaiting {
			t.Errorf("%s: eligibility = %v (%s), want waiting", id, eligible, reason)
		}
	}
	if doomed := gs.DoomedQueued(); len(doomed) != 0 {
		t.Errorf("doomed = %v, want none", doomed)
	}
}

// TestLeavingTheQueueEndsTheWait covers every way out of it other than a dispatch.
func TestLeavingTheQueueEndsTheWait(t *testing.T) {
	for name, leave := range map[string]func(gs *GlobalScheduler) bool{
		"cancel": func(gs *GlobalScheduler) bool { _, ok := gs.Cancel("j"); return ok },
		"fail":   func(gs *GlobalScheduler) bool { _, ok := gs.FailQueued("j", "doomed"); return ok },
		// A later attempt than the one that failed.
		"adopt": func(gs *GlobalScheduler) bool { return gs.AdoptRunning("j", "node-1", 2, time.Now()) },
	} {
		t.Run(name, func(t *testing.T) {
			gs := retryingJob(t, time.Now().Add(time.Hour))
			if !leave(gs) {
				t.Fatal("refused")
			}
			job, _ := gs.GetJob("j")
			if !job.NotBefore.IsZero() {
				t.Errorf("a %s job still has a retry time", job.State)
			}
			if gs.QueueLen() != 0 {
				t.Errorf("queue length = %d, want 0", gs.QueueLen())
			}
		})
	}
}

func TestNotBeforeIsOmittedWhenUnset(t *testing.T) {
	data, err := json.Marshal(newJob("j"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "not_before") {
		t.Errorf("an ordinary job carries not_before: %s", data)
	}
	data, err = json.Marshal(&Job{ID: "j", NotBefore: time.Unix(1700000000, 0)})
	if err != nil || !strings.Contains(string(data), `"not_before":`) {
		t.Errorf("not_before missing: %s, %v", data, err)
	}
}
