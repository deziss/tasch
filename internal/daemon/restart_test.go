package daemon

import (
	"path/filepath"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
)

// restarted returns a new master that has loaded what the old one saved.
func restarted(t *testing.T, old *testMaster) (m *testMaster, running []string) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	old.disk.mu.Lock()
	err = db.SaveChanges(&store.Changes{Jobs: old.disk.jobs, Groups: old.disk.groups, DeadLetters: old.disk.dead})
	old.disk.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := db.LoadJobs()
	if err != nil {
		t.Fatal(err)
	}
	m = newTestMaster(t)
	m.nodes = old.nodes
	fillIndex(m.index, db, saved, historyStart(m.cfg))
	return m, restoreJobs(m.queue, saved)
}

func (m *testMaster) report(t *testing.T, j *scheduler.Job, success bool, errMsg string) {
	t.Helper()
	if _, err := m.ReportResult(adminCtx(), &pb.ReportResultRequest{
		JobId: j.ID, WorkerNode: j.WorkerNode, Success: success, Error: errMsg, Attempt: j.Attempt,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAWaitingRetrySurvivesARestart(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	after := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "y", DependsOn: []string{id}})
	m.report(t, m.startJob(t, id, "node-a"), false, "exit status 1")

	// The retry may still succeed, so the job depending on it must not be given up.
	failDoomedDependents(m.schedulerServer)
	if j, _ := m.queue.GetJob(after); j.State != scheduler.StateQueued {
		t.Errorf("the dependent job is %s while its dependency is waiting to be retried", j.State)
	}

	m, _ = restarted(t, m)
	j, ok := m.queue.GetJob(id)
	if !ok || j.State != scheduler.StateQueued || j.RetryCount != 1 || j.Error != "exit status 1" {
		t.Fatalf("after the restart: %+v", j)
	}
	if wait := time.Until(j.NotBefore); wait < 5*time.Second || wait > 10*time.Second {
		t.Errorf("the retry is due in %s, want about 10s", wait)
	}
	if r := m.queue.PeekRunnable(); r != nil {
		t.Errorf("%s may start before its retry is due", r.ID)
	}
}

func TestCancelStopsAWaitingRetry(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	m.report(t, m.startJob(t, id, "node-a"), false, "exit status 1")
	r, err := m.CancelJob(adminCtx(), &pb.CancelJobRequest{JobId: id})
	if err != nil || r.Status != "CANCELLED" {
		t.Fatalf("%v %v", r, err)
	}
	if got := m.disk.state(id); got != scheduler.StateCancelled {
		t.Errorf("on disk: %q", got)
	}
}

func TestAFailedDependencyStillCountsAfterARestart(t *testing.T) {
	m := newTestMaster(t)
	m.cfg.MaxRetries = 0
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	after := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "y", DependsOn: []string{id}})
	m.report(t, m.startJob(t, id, "node-a"), false, "exit status 1")

	m, _ = restarted(t, m)
	if r := m.queue.PeekRunnable(); r != nil {
		t.Errorf("%s would run although its dependency failed", r.ID)
	}
	failDoomedDependents(m.schedulerServer)
	if j, _ := m.queue.GetJob(after); j.State != scheduler.StateFailed {
		t.Errorf("the dependent job is %s, want FAILED", j.State)
	}
}

func TestExhaustedRetriesAreSavedWithTheirDeadLetter(t *testing.T) {
	m := newTestMaster(t)
	m.cfg.MaxRetries = 1
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	m.report(t, m.startJob(t, id, "node-a"), false, "first")
	m.report(t, m.startJob(t, id, "node-a"), false, "second")
	m.disk.mu.Lock()
	defer m.disk.mu.Unlock()
	if d := m.disk.dead[id]; d == nil || d.Error != "second" || d.State != scheduler.StateFailed {
		t.Errorf("dead letter: %+v", d)
	}
}

// After a restart, a job whose dispatch was saved but perhaps never sent goes back to the queue.
// One that had started is failed, as it may have run.
func TestUnclaimedJobsAfterARestart(t *testing.T) {
	old := adoptionGracePeriod
	adoptionGracePeriod = time.Millisecond
	defer func() { adoptionGracePeriod = old }()

	m := newTestMaster(t)
	ids := map[string]string{}
	for _, name := range []string{"never started", "started"} {
		ids[name] = m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: name})
	}
	m.startJob(t, ids["never started"], "node-a")
	j := m.startJob(t, ids["started"], "node-a")
	if _, err := m.AcknowledgeStart(adminCtx(), &pb.AcknowledgeStartRequest{JobId: j.ID, WorkerNode: "node-a", Attempt: j.Attempt}); err != nil {
		t.Fatal(err)
	}
	if err := m.confirmSaved(adminCtx(), "test"); err != nil {
		t.Fatal(err)
	}

	m, running := restarted(t, m)
	reapUnclaimedJobs(m.schedulerServer, running)
	if j, _ := m.queue.GetJob(ids["never started"]); j.State != scheduler.StateQueued {
		t.Errorf("the job that never started is %s, want QUEUED", j.State)
	}
	if j, _ := m.queue.GetJob(ids["started"]); j.State != scheduler.StateFailed {
		t.Errorf("the job that started is %s, want FAILED", j.State)
	}
}

// A worker that comes back late may still claim a job that has since been given to another worker.
func TestAClaimForAnOldAttemptIsRefused(t *testing.T) {
	m := newTestMaster(t)
	sent := connectWorkers(t, m, "node-a")
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	first := m.startJob(t, id, "node-a")
	m.state.RequeueRunning(id, 0, scheduler.AttemptNotStarted, "")
	m.startJob(t, id, "node-b")

	claims := []*pb.RunningJob{{JobId: id, Attempt: first.Attempt}}
	m.adoptReportedJobs("node-a", claims)
	m.stopRefusedJobs("node-a", claims)
	if j, _ := m.queue.GetJob(id); j.WorkerNode != "node-b" {
		t.Errorf("the job moved to %s", j.WorkerNode)
	}
	select {
	case msg := <-sent["node-a"]:
		if msg.Action != "cancel" || msg.Attempt != first.Attempt {
			t.Errorf("node-a was told %q for attempt %d", msg.Action, msg.Attempt)
		}
	default:
		t.Error("node-a was not told to stop")
	}
}

// A result can arrive while the jobs of a lost worker are being failed. What the job has become in
// the meantime must be left alone.
func TestALostWorkerOnlyFailsWhatItWasRunning(t *testing.T) {
	m := newTestMaster(t)
	ids := make([]string, 3)
	for i := range ids {
		ids[i] = m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
		m.startJob(t, ids[i], "node-a")
	}
	lost := m.queue.RunningJobsOnNode("node-a")

	first, _ := m.queue.GetJob(ids[0])
	m.report(t, first, false, "exit status 1") // now waiting for its retry
	m.state.RequeueRunning(ids[1], 0, scheduler.AttemptNotStarted, "")
	m.startJob(t, ids[1], "node-b") // now running elsewhere

	m.failLostJobs(lost)
	for i, want := range []string{scheduler.StateQueued, scheduler.StateRunning, scheduler.StateFailed} {
		if j, _ := m.queue.GetJob(ids[i]); j.State != want {
			t.Errorf("job %d is %s, want %s", i, j.State, want)
		}
	}
	if n := m.queue.QueueLen(); n != 1 {
		t.Errorf("%d jobs in the queue, want the retry only", n)
	}
}
