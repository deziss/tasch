package scheduler

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// outcomes lists a job's attempts as "number worker outcome: reason".
func outcomes(t *testing.T, gs *GlobalScheduler, id string) []string {
	t.Helper()
	job, ok := gs.GetJob(id)
	if !ok {
		t.Fatalf("no job %s", id)
	}
	var out []string
	for _, a := range job.Attempts {
		out = append(out, fmt.Sprintf("%d %s %s: %s", a.Number, a.WorkerNode, a.Outcome, a.Reason))
		if a.StartTime.IsZero() {
			t.Errorf("attempt %d has no start", a.Number)
		}
		if running := a.Outcome == AttemptRunning; running != a.EndTime.IsZero() {
			t.Errorf("attempt %d is %s and ended at %v", a.Number, a.Outcome, a.EndTime)
		}
	}
	return out
}

func wantOutcomes(t *testing.T, gs *GlobalScheduler, id string, want ...string) {
	t.Helper()
	if got := outcomes(t, gs, id); !reflect.DeepEqual(got, want) {
		t.Errorf("attempts:\n got %q\nwant %q", got, want)
	}
}

// dispatched starts a queued job.
func dispatched(t *testing.T, gs *GlobalScheduler, id, node string) int64 {
	t.Helper()
	gs.RemoveByID(id)
	attempt, ok := gs.MarkRunning(id, node)
	if !ok {
		t.Fatalf("could not start %s", id)
	}
	return attempt
}

func TestEachEndOfAnAttemptIsRecorded(t *testing.T) {
	for name, tt := range map[string]struct {
		end  func(gs *GlobalScheduler)
		want string
	}{
		"still running": {func(*GlobalScheduler) {}, "RUNNING: "},
		"completed":     {func(gs *GlobalScheduler) { gs.MarkCompleted("j", true, "out", "") }, "COMPLETED: "},
		"failed":        {func(gs *GlobalScheduler) { gs.MarkCompleted("j", false, "", "exit 1") }, "FAILED: exit 1"},
		"cancelled":     {func(gs *GlobalScheduler) { gs.Cancel("j") }, "CANCELLED: "},
		"walltime":      {func(gs *GlobalScheduler) { gs.CancelFor("j", "too long") }, "CANCELLED: too long"},
		"worker lost":   {func(gs *GlobalScheduler) { gs.FailAttempt("j", 1, LostWithWorker) }, "LOST: " + LostWithWorker},
		"unclaimed":     {func(gs *GlobalScheduler) { gs.MarkCompleted("j", false, "", LostInRestart) }, "LOST: " + LostInRestart},
		"retried":       {func(gs *GlobalScheduler) { gs.Retry("j", 1, time.Now(), "", "exit 2") }, "FAILED: exit 2"},
		"preempted": {func(gs *GlobalScheduler) { gs.RequeueRunningJob("j", 1, AttemptPreempted, "made room for k") },
			"PREEMPTED: made room for k"},
		"not started": {func(gs *GlobalScheduler) { gs.RequeueRunningJob("j", 0, AttemptNotStarted, "no reply") },
			"NOT_STARTED: no reply"},
		"requeued": {func(gs *GlobalScheduler) { _, _ = gs.Requeue("j", false) }, "NOT_STARTED: "},
	} {
		t.Run(name, func(t *testing.T) {
			gs := NewGlobalScheduler()
			runningJob(t, gs, newJob("j"))
			tt.end(gs)
			wantOutcomes(t, gs, "j", "1 node-1 "+tt.want)
		})
	}
}

func TestARetryAddsAnAttempt(t *testing.T) {
	gs := retryingJob(t, time.Time{})
	dispatched(t, gs, "j", "node-2")
	gs.MarkCompleted("j", true, "", "")
	wantOutcomes(t, gs, "j", "1 node-1 FAILED: exit 1", "2 node-2 COMPLETED: ")
}

func TestCancellingAQueuedJobLeavesItsAttemptsAlone(t *testing.T) {
	gs := retryingJob(t, time.Now().Add(time.Hour))
	gs.Cancel("j")
	wantOutcomes(t, gs, "j", "1 node-1 FAILED: exit 1")

	if err := gs.Enqueue(newJob("never")); err != nil {
		t.Fatal(err)
	}
	gs.Cancel("never")
	wantOutcomes(t, gs, "never")
}

// A worker that claims its job back never stopped running it.
func TestAdoptingAnEndedAttemptReopensIt(t *testing.T) {
	for name, end := range map[string]func(gs *GlobalScheduler){
		"lost":        func(gs *GlobalScheduler) { gs.FailAttempt("j", 1, LostWithWorker) },
		"preempted":   func(gs *GlobalScheduler) { gs.RequeueRunningJob("j", 1, AttemptPreempted, "made room for k") },
		"not started": func(gs *GlobalScheduler) { gs.RequeueRunningJob("j", 1, AttemptNotStarted, "no reply") },
		"nothing":     func(*GlobalScheduler) {},
	} {
		t.Run(name, func(t *testing.T) {
			gs := NewGlobalScheduler()
			runningJob(t, gs, newJob("j"))
			end(gs)
			started := time.Now().Add(-time.Minute)
			if !gs.AdoptRunning("j", "node-1", 1, started) {
				t.Fatal("the claim was refused")
			}
			wantOutcomes(t, gs, "j", "1 node-1 RUNNING: ")
			if job, _ := gs.GetJob("j"); len(job.Attempts) == 1 && !job.Attempts[0].StartTime.Equal(started) {
				t.Errorf("started %v, want %v as the worker says", job.Attempts[0].StartTime, started)
			}
			gs.MarkCompleted("j", true, "", "")
			wantOutcomes(t, gs, "j", "1 node-1 COMPLETED: ")
		})
	}
}

// The dispatch of the claimed attempt may not be on record.
func TestAdoptingAnUnknownAttemptAddsIt(t *testing.T) {
	gs := NewGlobalScheduler()
	runningJob(t, gs, newJob("j"))
	if !gs.AdoptRunning("j", "node-2", 3, time.Time{}) {
		t.Fatal("the claim was refused")
	}
	wantOutcomes(t, gs, "j", "1 node-1 LOST: ", "3 node-2 RUNNING: ")
}

func TestOnlyTheLastAttemptsAreKept(t *testing.T) {
	gs := NewGlobalScheduler()
	if err := gs.Enqueue(newJob("j")); err != nil {
		t.Fatal(err)
	}
	for n := int64(1); n <= maxAttempts+1; n++ {
		dispatched(t, gs, "j", "node-1")
		if n <= maxAttempts {
			gs.RequeueRunningJob("j", n, AttemptNotStarted, "")
		}
	}
	job, _ := gs.GetJob("j")
	if len(job.Attempts) != maxAttempts {
		t.Fatalf("%d attempts kept, want %d", len(job.Attempts), maxAttempts)
	}
	if first, last := job.Attempts[0].Number, job.Attempts[maxAttempts-1].Number; first != 2 || last != maxAttempts+1 {
		t.Errorf("kept %d to %d, want 2 to %d", first, last, maxAttempts+1)
	}
}

// Every attempt is saved with the job each time it changes, so a long error must not add up.
func TestALongReasonIsShortened(t *testing.T) {
	gs := NewGlobalScheduler()
	runningJob(t, gs, newJob("j"))
	long := strings.Repeat("é", maxReason)
	gs.MarkCompleted("j", false, "", long)
	job, _ := gs.GetJob("j")
	if job.Error != long {
		t.Error("the job's own error was shortened")
	}
	if len(job.Attempts) != 1 {
		t.Fatalf("attempts: %+v", job.Attempts)
	}
	got := job.Attempts[0].Reason
	if len(got) > maxReason+len("…") || !strings.HasSuffix(got, "é…") {
		t.Errorf("reason has %d bytes and ends %q", len(got), got[max(0, len(got)-8):])
	}
}

func TestACopyHasItsOwnAttempts(t *testing.T) {
	gs := NewGlobalScheduler()
	runningJob(t, gs, newJob("j"))
	before, _ := gs.GetJob("j")
	gs.Cancel("j")
	if len(before.Attempts) != 1 || before.Attempts[0].Outcome != AttemptRunning {
		t.Errorf("the copy changed with the job: %+v", before.Attempts)
	}
}

// A job that v0.11.2 dispatched has no attempts on record when it ends.
func TestAJobFromBeforeAttemptsWereRecorded(t *testing.T) {
	const saved = `{"id":"j","state":"RUNNING","worker_node":"node-1","attempt":4,
		"start_time":"2026-12-30T10:00:00Z","end_time":"0001-01-01T00:00:00Z"}`
	var job Job
	if err := json.Unmarshal([]byte(saved), &job); err != nil {
		t.Fatal(err)
	}
	gs := NewGlobalScheduler()
	gs.Restore([]*Job{&job})
	wantOutcomes(t, gs, "j")
	gs.MarkCompleted("j", false, "", "exit 1")
	wantOutcomes(t, gs, "j", "4 node-1 FAILED: exit 1")
	if got, _ := gs.GetJob("j"); len(got.Attempts) == 1 && !got.Attempts[0].StartTime.Equal(job.StartTime) {
		t.Errorf("started %v, want %v", got.Attempts[0].StartTime, job.StartTime)
	}
}
