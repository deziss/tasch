package daemon

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// testDisk stands in for the database: it can be stalled, made to fail, and inspected.
type testDisk struct {
	mu      sync.Mutex
	ready   *sync.Cond
	stalled bool
	err     error
	saves   int
	jobs    map[string]*scheduler.Job
	groups  map[string]*scheduler.JobGroup
	dead    map[string]*scheduler.Job
}

func newTestDisk() *testDisk {
	d := &testDisk{
		jobs: map[string]*scheduler.Job{}, groups: map[string]*scheduler.JobGroup{},
		dead: map[string]*scheduler.Job{},
	}
	d.ready = sync.NewCond(&d.mu)
	return d
}

func (d *testDisk) save(c *store.Changes) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.saves++
	for d.stalled {
		d.ready.Wait()
	}
	if d.err != nil {
		return d.err
	}
	for id, j := range c.Jobs {
		d.jobs[id] = j
	}
	for id, g := range c.Groups {
		d.groups[id] = g
	}
	for id, j := range c.DeadLetters {
		d.dead[id] = j
	}
	return nil
}

func (d *testDisk) stall() { d.set(true, nil) }
func (d *testDisk) fail()  { d.set(false, errors.New("no space left on device")) }
func (d *testDisk) heal()  { d.set(false, nil) }

func (d *testDisk) set(stalled bool, err error) {
	d.mu.Lock()
	d.stalled, d.err = stalled, err
	d.mu.Unlock()
	d.ready.Broadcast()
}

// state is the job's state on disk, or empty.
func (d *testDisk) state(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if j := d.jobs[id]; j != nil {
		return j.State
	}
	return ""
}

func (d *testDisk) count() (jobs, groups, saves int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.jobs), len(d.groups), d.saves
}

func wantUnavailable(t *testing.T, what string, err error) {
	t.Helper()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("%s with a failing disk: %v, want Unavailable", what, err)
	}
}

func TestSubmitIsConfirmedOnlyOnceSaved(t *testing.T) {
	submits := map[string]func(*testMaster) (ids []string, err error){
		"single": func(m *testMaster) ([]string, error) {
			r, err := m.SubmitJob(adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
			return r.GetJobIds(), err
		},
		"array": func(m *testMaster) ([]string, error) {
			r, err := m.SubmitJob(adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", Array: "1-50"})
			return r.GetJobIds(), err
		},
		"gang": func(m *testMaster) ([]string, error) {
			r, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{CelRequirement: "true", Command: "x", NumNodes: 3})
			return r.GetJobIds(), err
		},
	}
	for name, submit := range submits {
		t.Run(name, func(t *testing.T) {
			m := newTestMaster(t)
			m.disk.stall()
			type answer struct {
				ids []string
				err error
			}
			answered := make(chan answer, 1)
			go func() {
				ids, err := submit(m)
				answered <- answer{ids, err}
			}()
			select {
			case a := <-answered:
				t.Fatalf("answered (%d jobs, err %v) before anything was saved", len(a.ids), a.err)
			case <-time.After(100 * time.Millisecond):
			}
			m.disk.heal()
			a := <-answered
			if a.err != nil {
				t.Fatal(a.err)
			}
			for _, id := range a.ids {
				if m.disk.state(id) != scheduler.StateQueued {
					t.Fatalf("%s was confirmed but is %q on disk", id, m.disk.state(id))
				}
			}
			jobs, groups, saves := m.disk.count()
			if saves != 1 {
				t.Errorf("%d jobs and %d groups took %d transactions, want one", jobs, groups, saves)
			}
			if name == "gang" && groups != 1 {
				t.Errorf("the gang's group was not saved with it")
			}
		})
	}
}

// Limits are checked under a lock. Waiting for the disk while holding it would allow one submission
// per disk write.
func TestSubmissionsShareAWriteWhenQuotasAreConfigured(t *testing.T) {
	m := newTestMaster(t, func(c *config.Config) {
		c.Accounts = []config.AccountConfig{{Name: "a", Users: []string{"root"}, MaxQueuedJobs: 1000}}
	})
	m.disk.stall()
	const n = 20
	errs := make(chan error, n)
	for range n {
		go func() {
			_, err := m.SubmitJob(adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
			errs <- err
		}()
	}
	waitUntil(t, func() bool { return m.queue.QueueLen() == n })
	m.disk.heal()
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if _, _, saves := m.disk.count(); saves > 2 {
		t.Errorf("%d submissions took %d disk writes", n, saves)
	}
}

func TestAFailedSaveIsNotAConfirmation(t *testing.T) {
	m := newTestMaster(t)
	m.disk.fail()
	_, err := m.SubmitJob(adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	wantUnavailable(t, "submit", err)
	queued := m.queue.QueuedJobs()
	if len(queued) != 1 || !strings.Contains(err.Error(), queued[0].ID) {
		t.Errorf("the error must name the job so that the user can check on it: %v", err)
	}

	// Until saving works again there is no point in accepting more.
	_, err = m.SubmitJob(adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	wantUnavailable(t, "second submit", err)
	if n := m.queue.QueueLen(); n != 1 {
		t.Errorf("%d jobs queued while saving fails, want 1", n)
	}

	m.disk.heal()
	waitUntil(t, func() bool { return m.persist.Err() == nil })
	m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
}

func TestCancelIsConfirmedOnlyOnceSaved(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	m.disk.fail()
	_, err := m.CancelJob(adminCtx(), &pb.CancelJobRequest{JobId: id})
	wantUnavailable(t, "cancel", err)
	// Asking again must not turn an unsaved cancel into "already cancelled".
	_, err = m.CancelJob(adminCtx(), &pb.CancelJobRequest{JobId: id})
	wantUnavailable(t, "second cancel", err)
	m.disk.heal()
	waitUntil(t, func() bool { return m.persist.Err() == nil })
	if _, err = m.CancelJob(adminCtx(), &pb.CancelJobRequest{JobId: id}); err != nil {
		t.Fatal(err)
	}
	if got := m.disk.state(id); got != scheduler.StateCancelled {
		t.Errorf("on disk: %q", got)
	}
}

func TestAResultIsAcknowledgedOnlyOnceSaved(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	j := m.startJob(t, id, "node-a")
	result := &pb.ReportResultRequest{JobId: id, WorkerNode: "node-a", Success: true, Output: "42", Attempt: j.Attempt}
	m.disk.fail()
	_, err := m.ReportResult(adminCtx(), result)
	wantUnavailable(t, "result", err)
	// The worker reports again. The job is no longer running, which used to be acknowledged.
	_, err = m.ReportResult(adminCtx(), result)
	wantUnavailable(t, "repeated result", err)
	m.disk.heal()
	waitUntil(t, func() bool { return m.persist.Err() == nil })
	if _, err = m.ReportResult(adminCtx(), result); err != nil {
		t.Fatal(err)
	}
	if got := m.disk.state(id); got != scheduler.StateCompleted {
		t.Errorf("on disk: %q", got)
	}
}

func TestStatusDoesNotShowUnsavedState(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	m.disk.fail()
	_, _ = m.CancelJob(adminCtx(), &pb.CancelJobRequest{JobId: id})
	_, err := m.GetJobStatus(adminCtx(), &pb.GetJobStatusRequest{JobId: id})
	wantUnavailable(t, "status", err)
}

// A dispatch that is sent but not saved is forgotten by a crash, and its attempt number is used
// again, for another worker.
func TestADispatchIsSentOnlyOnceSaved(t *testing.T) {
	m := newTestMaster(t)
	m.withNodes(member("node-a", nodeAd(8, 16000, 0)))
	sent := connectWorkers(t, m, "node-a")
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})

	m.disk.stall()
	ticked := make(chan struct{})
	go func() { schedulingTick(m.schedulerServer); close(ticked) }()
	select {
	case msg := <-sent["node-a"]:
		t.Fatalf("%s was sent before its dispatch was saved", msg.JobId)
	case <-time.After(100 * time.Millisecond):
	}
	m.disk.heal()
	<-ticked
	select {
	case msg := <-sent["node-a"]:
		if got := m.disk.state(id); msg.JobId != id || got != scheduler.StateRunning {
			t.Errorf("sent %s while the job was %q on disk", msg.JobId, got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("never sent")
	}
}

func TestNothingIsDispatchedWhileSavingFails(t *testing.T) {
	m := newTestMaster(t)
	m.withNodes(member("node-a", nodeAd(8, 16000, 0)), member("node-b", nodeAd(8, 16000, 0)))
	sent := connectWorkers(t, m, "node-a", "node-b")
	single := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", Priority: 20})
	gang, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{CelRequirement: "true", Command: "x", NumNodes: 2})
	if err != nil {
		t.Fatal(err)
	}
	m.disk.fail()
	for range 3 { // the first tick discovers the failure
		schedulingTick(m.schedulerServer)
	}
	for node, ch := range sent {
		select {
		case msg := <-ch:
			t.Errorf("%s was sent to %s", msg.JobId, node)
		default:
		}
	}
	for _, id := range append(gang.JobIds, single) {
		if j, _ := m.queue.GetJob(id); j.State != scheduler.StateQueued {
			t.Errorf("%s is %s, want it back in the queue", id, j.State)
		}
	}
	if g, _ := m.queue.GetGroup(gang.GroupId); g.State != "PENDING" {
		t.Errorf("the gang is %s, want PENDING", g.State)
	}
	if free := m.gpuTracker.AvailableCPUs("node-a", 8); free != 8 {
		t.Errorf("node-a has %d free CPUs, want all 8", free)
	}

	m.disk.heal()
	waitUntil(t, func() bool { return m.persist.Err() == nil })
	schedulingTick(m.schedulerServer)
	if len(sent["node-a"]) == 0 {
		t.Error("dispatching did not resume")
	}
}

func TestReadyReportsAFailingDisk(t *testing.T) {
	m := newTestMaster(t)
	m.withNodes(member("node-a", nodeAd(8, 16000, 0)))
	if ok, _ := m.readiness(); !ok {
		t.Fatal("not ready with a working disk")
	}
	m.disk.fail()
	_, _ = m.SubmitJob(adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	if ok, reason := m.readiness(); ok || !strings.Contains(reason, "no space left") {
		t.Errorf("ready=%v reason=%q", ok, reason)
	}
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// testPersist is a writer for tests that build a server by hand and do not look at the disk.
func testPersist() *store.Writer { return store.NewWriter(newTestDisk().save) }
