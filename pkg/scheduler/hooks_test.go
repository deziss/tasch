package scheduler

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

// TestHooksRunUnderTheSchedulerLock walks every operation that reports a change. Running the hook
// after unlocking is what let an older state be saved over a newer one, so a call site that slips
// back to doing that must fail here, by name.
func TestHooksRunUnderTheSchedulerLock(t *testing.T) {
	running := func(gs *GlobalScheduler) {
		_ = gs.Enqueue(newJob("j"))
		gs.RemoveByID("j")
		gs.MarkRunning("j", "n")
	}
	queued := func(gs *GlobalScheduler) { _ = gs.Enqueue(newJob("j")) }

	tests := []struct {
		name    string
		prepare func(gs *GlobalScheduler)
		change  func(gs *GlobalScheduler)
		calls   int
	}{
		{"Enqueue", nil, queued, 1},
		{"EnqueueBatch", nil, func(gs *GlobalScheduler) { _ = gs.EnqueueBatch([]*Job{newJob("a"), newJob("b")}) }, 2},
		{"MarkRunning", queued, func(gs *GlobalScheduler) { gs.RemoveByID("j"); gs.MarkRunning("j", "n") }, 1},
		{"MarkCompleted", running, func(gs *GlobalScheduler) { gs.MarkCompleted("j", true, "", "") }, 1},
		{"Cancel queued", queued, func(gs *GlobalScheduler) { gs.Cancel("j") }, 1},
		{"Cancel running", running, func(gs *GlobalScheduler) { gs.Cancel("j") }, 1},
		{"FailQueued", queued, func(gs *GlobalScheduler) { gs.FailQueued("j", "doomed") }, 1},
		{"Requeue", running, func(gs *GlobalScheduler) { _, _ = gs.Requeue("j", true) }, 1},
		{"RequeueRunningJob", running, func(gs *GlobalScheduler) { gs.RequeueRunningJob("j", 0, AttemptNotStarted, "") }, 1},
		{"AdoptRunning", queued, func(gs *GlobalScheduler) { gs.AdoptRunning("j", "n", 1, time.Now()) }, 1},
		{"RegisterGroup", nil, func(gs *GlobalScheduler) { gs.RegisterGroup(&JobGroup{GroupID: "g"}) }, 1},
		{"SetGroupState", func(gs *GlobalScheduler) { gs.RegisterGroup(&JobGroup{GroupID: "g"}) },
			func(gs *GlobalScheduler) { gs.SetGroupState("g", "RUNNING") }, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gs := NewGlobalScheduler()
			if tt.prepare != nil {
				tt.prepare(gs)
			}
			calls := 0
			check := func() {
				calls++
				if gs.mu.TryLock() {
					gs.mu.Unlock()
					t.Error("the hook ran without the scheduler lock held")
				}
			}
			gs.OnJobChange = func(job *Job) {
				check()
				if job == gs.jobs[job.ID] {
					t.Error("the hook was given the live job, not a snapshot")
				}
			}
			gs.OnGroupChange = func(g *JobGroup) {
				check()
				if g == gs.groups[g.GroupID] {
					t.Error("the hook was given the live group, not a snapshot")
				}
			}
			tt.change(gs)
			if calls != tt.calls {
				t.Errorf("hook ran %d times, want %d", calls, tt.calls)
			}
		})
	}
}

// TestHookOrderMatchesChangeOrder races the operations that compete for one job in production and
// checks that the last state handed to the hook is the job's real one. With hooks outside the lock
// a cancelled job could be saved as RUNNING, and came back from a restart still running.
func TestHookOrderMatchesChangeOrder(t *testing.T) {
	gs := NewGlobalScheduler()
	var mu sync.Mutex
	last := make(map[string]string)
	gs.OnJobChange = func(job *Job) {
		runtime.Gosched() // widen the window between the change and the record of it
		mu.Lock()
		last[job.ID] = job.State
		mu.Unlock()
	}

	const jobs = 300
	for i := 0; i < jobs; i++ {
		id := fmt.Sprintf("j%d", i)
		if err := gs.Enqueue(newJob(id)); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, op := range []func(){
			func() { // as Dispatch does
				if gs.RemoveByID(id) != nil {
					gs.MarkRunning(id, "n")
				}
			},
			func() { gs.Cancel(id) },
			func() { gs.MarkCompleted(id, false, "", "boom") },
			func() { gs.RequeueRunningJob(id, 0, AttemptNotStarted, "") },
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				op()
			}()
		}
		close(start)
		wg.Wait()
	}

	for i := 0; i < jobs; i++ {
		id := fmt.Sprintf("j%d", i)
		job, _ := gs.GetJob(id)
		if last[id] != job.State {
			t.Errorf("%s: the hook last saw %s, but the job is %s", id, last[id], job.State)
		}
	}
}
