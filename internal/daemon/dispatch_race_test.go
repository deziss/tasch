package daemon

import (
	"context"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc"
)

func simpleJob() *pb.SubmitJobRequest {
	return &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", CpusRequired: 4}
}

// actions drains what was sent to a worker.
func actions(ch <-chan *pb.DispatchMessage) (out []string) {
	for {
		select {
		case msg := <-ch:
			out = append(out, msg.Action)
		default:
			return out
		}
	}
}

func (m *testMaster) stateOf(id string) string {
	j, ok := m.queue.GetJob(id)
	if !ok {
		return ""
	}
	return j.State
}

// Whatever ends a job while its dispatch is being saved must keep it from being sent.
func TestAJobEndedWhileItsDispatchIsSavedIsNotSent(t *testing.T) {
	for name, end := range map[string]func(m *testMaster, id string){
		"cancel": func(m *testMaster, id string) {
			_, _ = m.CancelJob(adminCtx(), &pb.CancelJobRequest{JobId: id})
		},
		"drain": func(m *testMaster, _ string) {
			_, _ = m.CordonNode(adminCtx(), &pb.CordonNodeRequest{NodeName: "node-a", Cordon: true, Drain: true})
		},
		"worker lost": func(m *testMaster, _ string) {
			m.failLostJobs(m.queue.RunningJobsOnNode("node-a"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)))
			sent := connectWorkers(t, m, "node-a")
			id := m.submit(t, adminCtx(), simpleJob())
			m.disk.stall()
			ticked, ended := make(chan struct{}), make(chan struct{})
			go func() { schedulingTick(m.schedulerServer); close(ticked) }()
			waitUntil(t, func() bool { return m.stateOf(id) == scheduler.StateRunning })
			go func() { end(m, id); close(ended) }()
			waitUntil(t, func() bool { return m.stateOf(id) != scheduler.StateRunning })
			m.disk.heal()
			<-ticked
			<-ended
			for _, a := range actions(sent["node-a"]) {
				if a == "execute" {
					t.Errorf("the job was sent although it is %s", m.stateOf(id))
				}
			}
			if free := m.gpuTracker.AvailableCPUs("node-a", 8); free != 8 {
				t.Errorf("%d of 8 CPUs free; the job still holds some", free)
			}
		})
	}
}

// A late stop for one attempt must not take away what the next one holds.
func TestStoppingAnOldAttemptLeavesTheNewOneAlone(t *testing.T) {
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)))
	connectWorkers(t, m, "node-a")
	id := m.submit(t, adminCtx(), simpleJob())
	old := m.startJob(t, id, "node-b")
	m.state.RequeueRunning(id, old.Attempt, scheduler.AttemptNotStarted, "")
	schedulingTick(m.schedulerServer)
	m.stopAttempt(old)
	if free := m.gpuTracker.AvailableCPUs("node-a", 8); free != 4 {
		t.Errorf("%d of 8 CPUs free, want 4", free)
	}
}

func TestAGangThatLosesARankWhileItIsSavedEnds(t *testing.T) {
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)), member("node-b", nodeAd(8, 16000, 0)))
	sent := connectWorkers(t, m, "node-a", "node-b")
	g, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{CelRequirement: "true", Command: "x", NumNodes: 2})
	if err != nil {
		t.Fatal(err)
	}
	m.disk.stall()
	ticked := make(chan struct{})
	go func() { schedulingTick(m.schedulerServer); close(ticked) }()
	waitUntil(t, func() bool { return m.stateOf(g.JobIds[1]) == scheduler.StateRunning })
	j, _ := m.queue.GetJob(g.JobIds[0])
	m.failLostJobs([]*scheduler.Job{j})
	m.disk.fail()
	<-ticked
	m.disk.heal()
	waitUntil(t, func() bool { return m.persist.Err() == nil })
	if group, _ := m.queue.GetGroup(g.GroupId); group.State != "FAILED" {
		t.Errorf("the group is %s, want FAILED", group.State)
	}
	if s := m.stateOf(g.JobIds[1]); s != scheduler.StateCancelled {
		t.Errorf("the other rank is %s, want CANCELLED", s)
	}
	for node, ch := range sent {
		for _, a := range actions(ch) {
			if a == "execute" {
				t.Errorf("a rank was sent to %s", node)
			}
		}
	}
}

func TestAGangWhoseDispatchWasNotSavedIsTriedAgain(t *testing.T) {
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)), member("node-b", nodeAd(8, 16000, 0)))
	sent := connectWorkers(t, m, "node-a", "node-b")
	g, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{CelRequirement: "true", Command: "x", NumNodes: 2})
	if err != nil {
		t.Fatal(err)
	}
	m.disk.fail()
	schedulingTick(m.schedulerServer)
	if group, _ := m.queue.GetGroup(g.GroupId); group.State != "PENDING" {
		t.Fatalf("the group is %s, want PENDING", group.State)
	}
	m.disk.heal()
	waitUntil(t, func() bool { return m.persist.Err() == nil })
	schedulingTick(m.schedulerServer)
	for node, ch := range sent {
		if a := actions(ch); len(a) != 1 || a[0] != "execute" {
			t.Errorf("%s got %v, want one execute", node, a)
		}
	}
}

func TestAGangInterruptedByARestartEnds(t *testing.T) {
	grace := adoptionGracePeriod
	adoptionGracePeriod = time.Millisecond
	defer func() { adoptionGracePeriod = grace }()
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)), member("node-b", nodeAd(8, 16000, 0)))
	connectWorkers(t, m, "node-a", "node-b")
	g, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{CelRequirement: "true", Command: "x", NumNodes: 2})
	if err != nil {
		t.Fatal(err)
	}
	schedulingTick(m.schedulerServer)
	m2, running := restarted(t, m)
	m.disk.mu.Lock()
	group := m.disk.groups[g.GroupId].Copy()
	m.disk.mu.Unlock()
	restoreGroups(m2.queue, []*scheduler.JobGroup{group}, func(*scheduler.JobGroup) error { return nil })
	reapUnclaimedJobs(m2.schedulerServer, running)
	for _, id := range g.JobIds {
		if s := m2.stateOf(id); s != scheduler.StateFailed {
			t.Errorf("rank %s is %s, want FAILED: nothing starts a rank of a failed group", id, s)
		}
	}
}

// The worker did not hear that its result was recorded, so it still claims the attempt.
func TestAClaimForAnAttemptThatFailedIsRefused(t *testing.T) {
	for name, retries := range map[string]int{"retry waiting": 1, "no retries left": 0} {
		t.Run(name, func(t *testing.T) {
			m := newTestMaster(t, func(c *config.Config) { c.MaxRetries = retries })
			id := m.submit(t, adminCtx(), simpleJob())
			j := m.startJob(t, id, "node-a")
			m.report(t, j, false, "exit status 1")
			before := m.stateOf(id)
			m2, _ := restarted(t, m)
			if before == scheduler.StateFailed {
				m2 = m // a finished job is not loaded again
			}
			m2.adoptReportedJobs("node-a", []*pb.RunningJob{{JobId: id, Attempt: j.Attempt}})
			if s := m2.stateOf(id); s != before {
				t.Errorf("%s after the claim, want %s", s, before)
			}
			m2.report(t, j, false, "exit status 1")
			after, _ := m2.queue.GetJob(id)
			if after.State != before || after.RetryCount != retries {
				t.Errorf("%s with %d retries used, want %s with %d", after.State, after.RetryCount, before, retries)
			}
		})
	}
}

func TestAWorkerThatComesBackKeepsItsJob(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), simpleJob())
	j := m.startJob(t, id, "node-a")
	m.failLostJobs([]*scheduler.Job{j})
	m.adoptReportedJobs("node-a", []*pb.RunningJob{{JobId: id, Attempt: j.Attempt}})
	if s := m.stateOf(id); s != scheduler.StateRunning {
		t.Errorf("the job is %s although its worker is still running it", s)
	}
}

func TestPreemptionWaitsForTheDisk(t *testing.T) {
	setup := func(t *testing.T) (*testMaster, <-chan *pb.DispatchMessage, victim) {
		m := newTestMaster(t)
		sent := connectWorkers(t, m, "node-a")
		id := m.submit(t, adminCtx(), simpleJob())
		j := m.startJob(t, id, "node-a")
		m.gpuTracker.Allocate("node-a", id, 0, 4, 0, 0)
		waitUntil(t, func() bool { return m.persist.Pending() == 0 })
		return m, sent["node-a"], victim{job: j, node: "node-a"}
	}
	t.Run("saved", func(t *testing.T) {
		m, sent, v := setup(t)
		m.disk.stall()
		done := make(chan struct{})
		go func() { evict(m.schedulerServer, &scheduler.Job{ID: "urgent"}, []victim{v}); close(done) }()
		waitUntil(t, func() bool { return m.stateOf(v.job.ID) == scheduler.StateQueued })
		time.Sleep(50 * time.Millisecond)
		if a := actions(sent); len(a) != 0 {
			t.Errorf("sent %v before the change was saved", a)
		}
		m.disk.heal()
		<-done
		if a := actions(sent); len(a) != 1 || a[0] != "cancel" {
			t.Errorf("sent %v, want one cancel", a)
		}
		if free := m.gpuTracker.AvailableCPUs("node-a", 8); free != 8 {
			t.Errorf("%d of 8 CPUs free", free)
		}
	})
	t.Run("not saved", func(t *testing.T) {
		m, sent, v := setup(t)
		m.disk.fail()
		evict(m.schedulerServer, &scheduler.Job{ID: "urgent"}, []victim{v})
		if s := m.stateOf(v.job.ID); s != scheduler.StateRunning {
			t.Errorf("the job is %s, want RUNNING: nothing stopped it", s)
		}
		if a := actions(sent); len(a) != 0 {
			t.Errorf("sent %v", a)
		}
		if free := m.gpuTracker.AvailableCPUs("node-a", 8); free != 4 {
			t.Errorf("%d of 8 CPUs free, want 4", free)
		}
	})
}

// fakeDispatchStream is a worker's end of WatchDispatch.
type fakeDispatchStream struct {
	grpc.ServerStream
	ctx  context.Context
	sent chan *pb.DispatchMessage
}

func (s *fakeDispatchStream) Context() context.Context { return s.ctx }
func (s *fakeDispatchStream) Send(m *pb.DispatchMessage) error {
	s.sent <- m
	return nil
}

// The cancel could not reach the worker while it was away. It must get it when it comes back.
func TestAReconnectingWorkerIsToldToStopACancelledJob(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), simpleJob())
	j := m.startJob(t, id, "node-a")
	if _, err := m.CancelJob(adminCtx(), &pb.CancelJobRequest{JobId: id}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(adminCtx())
	defer cancel()
	stream := &fakeDispatchStream{ctx: ctx, sent: make(chan *pb.DispatchMessage, 4)}
	go func() {
		_ = m.WatchDispatch(&pb.WatchDispatchRequest{
			NodeName: "node-a", RunningJobs: []*pb.RunningJob{{JobId: id, Attempt: j.Attempt}},
		}, stream)
	}()
	select {
	case msg := <-stream.sent:
		if msg.Action != "cancel" || msg.JobId != id || msg.Attempt != j.Attempt {
			t.Errorf("sent %v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Error("the worker was not told to stop the job")
	}
}
