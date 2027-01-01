package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/protobuf/proto"
)

func fullJob(state string) *scheduler.Job {
	at := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	return &scheduler.Job{
		ID: "j1", State: state, User: "alice", Account: "vision", Partition: "gpu", Requirement: "ad.gpu_count > 0",
		Command: "train", Output: "out", Error: "err", WorkerNode: "node-a", Priority: 30, BasePriority: 10,
		GPUsRequired: 2, CPUsRequired: 4, MemoryRequiredMB: 512, WalltimeSeconds: 60,
		DependsOn: []string{"j0"}, DependencyMode: "afterany", EnvVars: map[string]string{"TOKEN": "hunter2", "A": "1"},
		ArrayID: "arr", ArrayIndex: 3, ArraySpec: "1-9%2", GroupID: "dj", RetryCount: 1, MaxRetries: 3, NotBefore: at.Add(time.Minute),
		SubmitTime: at, StartTime: at.Add(time.Second), EndTime: at.Add(time.Hour),
		Attempts: []scheduler.Attempt{
			{Number: 1, WorkerNode: "node-b", StartTime: at, EndTime: at.Add(time.Second), Outcome: "FAILED", Reason: "exit status 1"},
			{Number: 2, WorkerNode: "node-a", StartTime: at.Add(time.Second), Outcome: "RUNNING"},
		},
	}
}

func TestGetJobStatusHasEveryField(t *testing.T) {
	done := fullJob("FAILED")
	at := done.SubmitTime.Unix()
	want := &pb.GetJobStatusResponse{
		JobId: "j1", State: "FAILED", WorkerNode: "node-a", Command: "train", Output: "out", Error: "err",
		SubmitTime: at, StartTime: at + 1, EndTime: at + 3600, GroupId: "dj", DependsOn: []string{"j0"},
		ArrayId: "arr", ArrayIndex: 3, Partition: "gpu", Account: "vision", User: "alice", Priority: 10,
		Requirement: "ad.gpu_count > 0", GpusRequired: 2, CpusRequired: 4, MemoryRequiredMb: 512, WalltimeSeconds: 60,
		DependencyMode: "afterany", EnvNames: []string{"A", "TOKEN"}, ArraySpec: "1-9%2", NumNodes: 4, MasterPort: 29500,
		RetryCount: 1, MaxRetries: 3, NotBefore: at + 60,
		Attempts: []*pb.JobAttempt{
			{Attempt: 1, WorkerNode: "node-b", StartTime: at, EndTime: at + 1, Outcome: "FAILED", Reason: "exit status 1"},
			{Attempt: 2, WorkerNode: "node-a", StartTime: at + 1, Outcome: "RUNNING"},
		},
	}
	for where, put := range map[string]func(*testMaster) error{
		"memory":       func(m *testMaster) error { m.queue.Restore([]*scheduler.Job{done}); return nil },
		"records":      func(m *testMaster) error { return m.store.SaveJob(done) },
		"dead letters": func(m *testMaster) error { return m.store.SaveDeadLetter(done) },
	} {
		t.Run(where, func(t *testing.T) {
			m := newTestMaster(t)
			m.store = openStore(t)
			m.queue.RegisterGroup(&scheduler.JobGroup{GroupID: "dj", NumNodes: 4, MasterPort: 29500, State: "FAILED"})
			if err := put(m); err != nil {
				t.Fatal(err)
			}
			got, err := m.GetJobStatus(userCtx("alice"), &pb.GetJobStatusRequest{JobId: "j1"})
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
			if strings.Contains(got.String(), "hunter2") {
				t.Error("the value of a variable was returned")
			}
			wantHidden(t, m, "j1")
		})
	}
}

// wantHidden checks that bob gets the same answer for a job of alice's as for one that never existed.
func wantHidden(t *testing.T, m *testMaster, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(userCtx("bob"), time.Second)
	defer cancel()
	hidden, err := m.GetJobStatus(ctx, &pb.GetJobStatusRequest{JobId: id})
	if err != nil {
		t.Fatalf("a hidden job: %v", err)
	}
	unknown, err := m.GetJobStatus(ctx, &pb.GetJobStatusRequest{JobId: "never"})
	if err != nil || unknown.State != "NOT_FOUND" { // what the v0.11.2 CLI expects
		t.Fatalf("an unknown job: %v %v", unknown, err)
	}
	unknown.JobId = id
	if !proto.Equal(hidden, unknown) {
		t.Errorf("a hidden job gives\n%v\nan unknown one\n%v", hidden, unknown)
	}
}

// With a disk that hangs, the owner has to wait for their job to be saved. For anyone else that wait
// would show that the job exists.
func TestAHiddenJobThatIsNotSavedLooksUnknown(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, userCtx("alice"), simpleJob())
	m.disk.stall()
	m.startJob(t, id, "node-a")
	wantHidden(t, m, id)
}

func TestCanCancel(t *testing.T) {
	for state, want := range map[string]bool{"QUEUED": true, "RUNNING": true, "FAILED": false, "COMPLETED": false, "CANCELLED": false} {
		m := newTestMaster(t)
		m.queue.Restore([]*scheduler.Job{fullJob(state)})
		got, err := m.GetJobStatus(userCtx("alice"), &pb.GetJobStatusRequest{JobId: "j1"})
		if err != nil || got.CanCancel != want || got.State != state {
			t.Errorf("%s: %v, %v", state, got, err)
		}
	}
}

func TestTimesThatAreNotSetAreZero(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), simpleJob())
	got, err := m.GetJobStatus(adminCtx(), &pb.GetJobStatusRequest{JobId: id})
	if err != nil || got.StartTime != 0 || got.EndTime != 0 || got.NotBefore != 0 || got.SubmitTime == 0 {
		t.Errorf("%v %v", got, err)
	}
}
