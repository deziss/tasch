package daemon

import (
	"context"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/pkg/scheduler"
)

func (m *testMaster) wantAttempts(t *testing.T, id string, want ...scheduler.Attempt) {
	t.Helper()
	job, ok := m.queue.GetJob(id)
	if !ok || len(job.Attempts) != len(want) {
		t.Fatalf("job %+v, want %d attempts", job, len(want))
	}
	for i, w := range want {
		if a := job.Attempts[i]; a.WorkerNode != w.WorkerNode || a.Outcome != w.Outcome || a.Reason != w.Reason {
			t.Errorf("attempt %d = %+v, want %+v", i+1, a, w)
		}
	}
}

func TestAttemptsSurviveARestart(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	m.report(t, m.startJob(t, id, "node-a"), false, "exit status 1")
	failed := scheduler.Attempt{WorkerNode: "node-a", Outcome: "FAILED", Reason: "exit status 1"}

	// The dispatch is saved, but the master stops before the worker confirms it.
	m.startJob(t, id, "node-b")
	if err := m.confirmSaved(adminCtx(), "test"); err != nil {
		t.Fatal(err)
	}
	m, running := restarted(t, m)
	m.wantAttempts(t, id, failed, scheduler.Attempt{WorkerNode: "node-b", Outcome: "RUNNING"})
	reapUnclaimedJobs(m.schedulerServer, running)
	m.wantAttempts(t, id, failed, scheduler.Attempt{WorkerNode: "node-b", Outcome: "NOT_STARTED",
		Reason: "the master restarted before a worker started it"})
}

func TestALostWorkersAttemptIsReopenedWhenItReturns(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	job := m.startJob(t, id, "node-a")
	m.failLostJobs(m.queue.RunningJobsOnNode("node-a"))
	m.wantAttempts(t, id, scheduler.Attempt{WorkerNode: "node-a", Outcome: "LOST", Reason: scheduler.LostWithWorker})
	m.adoptReportedJobs("node-a", []*pb.RunningJob{{JobId: id, Attempt: job.Attempt}})
	m.wantAttempts(t, id, scheduler.Attempt{WorkerNode: "node-a", Outcome: "RUNNING"})
}

func TestPreemptionNamesTheJobItMadeRoomFor(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	job := m.startJob(t, id, "node-a")
	evict(m.schedulerServer, &scheduler.Job{ID: "urgent"}, []victim{{job: job, node: "node-a"}})
	m.wantAttempts(t, id, scheduler.Attempt{WorkerNode: "node-a", Outcome: "PREEMPTED", Reason: "made room for urgent"})
}

func TestDrainingANodeSaysSoOnTheAttempt(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	m.startJob(t, id, "node-a")
	if _, err := m.CordonNode(adminCtx(), &pb.CordonNodeRequest{NodeName: "node-a", Cordon: true, Drain: true}); err != nil {
		t.Fatal(err)
	}
	m.wantAttempts(t, id, scheduler.Attempt{WorkerNode: "node-a", Outcome: "CANCELLED", Reason: "node node-a was drained"})
}

// The loops that end attempts on a timer, run for as long as they need to notice.
func TestTimedOutAttempts(t *testing.T) {
	t.Parallel()
	m := newTestMaster(t)
	slow := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", WalltimeSeconds: 1})
	silent := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "y"})
	m.startJob(t, slow, "node-a")
	m.startJob(t, silent, "node-b")
	m.dispatchPendingMu.Lock()
	m.dispatchPending[silent] = time.Now().Add(-time.Minute)
	m.dispatchPendingMu.Unlock()

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	go func() { walltimeEnforcer(ctx, m.schedulerServer); done <- struct{}{} }()
	go func() { dispatchTimeoutEnforcer(ctx, m.schedulerServer); done <- struct{}{} }()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if len(m.queue.RunningJobs()) == 0 {
			break
		}
	}
	stop()
	<-done
	<-done
	m.wantAttempts(t, slow, scheduler.Attempt{WorkerNode: "node-a", Outcome: "CANCELLED", Reason: "exceeded its walltime of 1 s"})
	m.wantAttempts(t, silent, scheduler.Attempt{WorkerNode: "node-b", Outcome: "NOT_STARTED",
		Reason: "the worker never confirmed that it started"})
}
