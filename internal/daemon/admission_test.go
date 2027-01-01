package daemon

import (
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// teamAccounts configures one account with a queued limit and partitions with access rules.
func teamAccounts(cfg *config.Config) {
	cfg.Accounts = []config.AccountConfig{
		{Name: "ml", Users: []string{"alice"}, MaxQueuedJobs: 3},
		{Name: "gpu-capped", Users: []string{"carol"}, MaxGPUs: 2},
		{Name: "other", Users: []string{"bob"}},
	}
	cfg.Partitions = []config.PartitionConfig{
		{Name: "batch", Default: true, MaxWalltimeSeconds: 600},
		{Name: "private", AllowedAccounts: []string{"other"}},
	}
}

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("code = %s (%v), want %s", got, err, want)
	}
}

// A negative GPU count used to reach the GPU tracker, which sizes a slice with it and panics in
// the scheduler goroutine, taking the master down.
func TestSubmitRejectsNegativeResources(t *testing.T) {
	m := newTestMaster(t)
	for name, req := range map[string]*pb.SubmitJobRequest{
		"gpus":     {GpusRequired: -1},
		"cpus":     {CpusRequired: -1},
		"memory":   {MemoryRequiredMb: -1},
		"walltime": {WalltimeSeconds: -1},
		"array":    {GpusRequired: -1, Array: "1-2"},
	} {
		t.Run(name, func(t *testing.T) {
			req.CelRequirement, req.Command = "true", "echo"
			_, err := m.SubmitJob(adminCtx(), req)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
	if n := len(m.queue.QueuedJobs()); n != 0 {
		t.Fatalf("%d refused jobs were queued", n)
	}
}

func TestSubmitDistributedRejectsOutOfRangeValues(t *testing.T) {
	m := newTestMaster(t)
	for name, req := range map[string]*pb.SubmitDistributedJobRequest{
		"walltime":      {NumNodes: 1, WalltimeSeconds: -1},
		"negative port": {NumNodes: 1, MasterPort: -1},
		"large port":    {NumNodes: 1, MasterPort: 65536},
		"nodes":         {NumNodes: maxGroupNodes + 1},
	} {
		t.Run(name, func(t *testing.T) {
			req.CelRequirement, req.Command = "true", "echo"
			_, err := m.SubmitDistributedJob(adminCtx(), req)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
}

// The queued limit counted an array as one job, so a single request could add 100,000.
func TestQueuedQuotaCountsEveryArrayTask(t *testing.T) {
	m := newTestMaster(t, teamAccounts)
	_, err := m.SubmitJob(userCtx("alice"), &pb.SubmitJobRequest{
		CelRequirement: "true", Command: "echo", Array: "1-4"})
	wantCode(t, err, codes.ResourceExhausted)

	if _, err := m.SubmitJob(userCtx("alice"), &pb.SubmitJobRequest{
		CelRequirement: "true", Command: "echo", Array: "1-3"}); err != nil {
		t.Fatalf("an array that fits the limit was refused: %v", err)
	}
	_, err = m.SubmitJob(userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "echo"})
	wantCode(t, err, codes.ResourceExhausted)
}

// Distributed jobs skipped accounts, partitions and quotas entirely.
func TestDistributedJobsAreSubjectToPolicy(t *testing.T) {
	m := newTestMaster(t, teamAccounts)
	submit := func(user string, edit func(*pb.SubmitDistributedJobRequest)) (*pb.SubmitDistributedJobResponse, error) {
		req := &pb.SubmitDistributedJobRequest{CelRequirement: "true", Command: "train", NumNodes: 2}
		edit(req)
		return m.SubmitDistributedJob(userCtx(user), req)
	}

	_, err := submit("alice", func(r *pb.SubmitDistributedJobRequest) { r.NumNodes = 4 })
	wantCode(t, err, codes.ResourceExhausted)
	_, err = submit("alice", func(r *pb.SubmitDistributedJobRequest) { r.Account = "other" })
	wantCode(t, err, codes.PermissionDenied)
	_, err = submit("alice", func(r *pb.SubmitDistributedJobRequest) { r.Partition = "private" })
	wantCode(t, err, codes.PermissionDenied)
	_, err = submit("alice", func(r *pb.SubmitDistributedJobRequest) { r.WalltimeSeconds = 601 })
	wantCode(t, err, codes.InvalidArgument)

	resp, err := submit("alice", func(*pb.SubmitDistributedJobRequest) {})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	for _, id := range resp.JobIds {
		job, _ := m.queue.GetJob(id)
		if job.Account != "ml" || job.Partition != "batch" || job.WalltimeSeconds != 600 {
			t.Errorf("rank %s: account %q, partition %q, walltime %d; want ml, batch, 600",
				id, job.Account, job.Partition, job.WalltimeSeconds)
		}
	}
}

// Ranks were queued one at a time, so a full queue left an incomplete gang that could never start.
func TestDistributedJobIsQueuedWholeOrNotAtAll(t *testing.T) {
	m := newTestMaster(t, func(cfg *config.Config) { cfg.MaxQueueSize = 2 })
	_, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{
		CelRequirement: "true", Command: "train", NumNodes: 3})
	wantCode(t, err, codes.ResourceExhausted)
	if n := len(m.queue.QueuedJobs()); n != 0 {
		t.Fatalf("%d ranks of a refused gang were left in the queue", n)
	}
	if n := len(m.queue.PendingGroups()); n != 0 {
		t.Fatalf("%d groups are pending for a refused gang", n)
	}
}

// connectWorkers subscribes fake workers, without which every dispatch is undone as undeliverable.
func connectWorkers(t *testing.T, m *testMaster, nodes ...string) map[string]<-chan *pb.DispatchMessage {
	t.Helper()
	sent := make(map[string]<-chan *pb.DispatchMessage, len(nodes))
	for _, node := range nodes {
		ch, stop := m.bus.Subscribe(node)
		t.Cleanup(stop)
		sent[node] = ch
	}
	return sent
}

func TestGangSchedulingSkipsCordonedNodes(t *testing.T) {
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)), member("node-b", nodeAd(8, 16000, 0)))
	connectWorkers(t, m, "node-a", "node-b")
	resp, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{
		CelRequirement: "true", Command: "train", NumNodes: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.state.Cordon("node-b", "maintenance", time.Now()); err != nil {
		t.Fatal(err)
	}
	dispatchGangGroups(m.schedulerServer)
	if running := m.queue.RunningJobs(); len(running) != 0 {
		t.Fatalf("%d ranks started although one of two nodes is cordoned", len(running))
	}

	if _, err := m.state.Uncordon("node-b"); err != nil {
		t.Fatal(err)
	}
	dispatchGangGroups(m.schedulerServer)
	if running := m.queue.RunningJobs(); len(running) != len(resp.JobIds) {
		t.Fatalf("%d ranks running after the uncordon, want %d", len(running), len(resp.JobIds))
	}
}

// Each rank fits beside the running job alone; together they do not.
func TestGangSchedulingRespectsRunningQuota(t *testing.T) {
	m := newTestMaster(t, teamAccounts).withNodes(
		member("node-a", nodeAd(8, 16000, 4)), member("node-b", nodeAd(8, 16000, 4)))
	connectWorkers(t, m, "node-a", "node-b")
	first := m.submit(t, userCtx("carol"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "true", GpusRequired: 1})
	m.startJob(t, first, "node-a")
	if _, err := m.SubmitDistributedJob(userCtx("carol"), &pb.SubmitDistributedJobRequest{
		CelRequirement: "true", Command: "train", NumNodes: 2, GpusPerNode: 1}); err != nil {
		t.Fatal(err)
	}
	dispatchGangGroups(m.schedulerServer)
	if running := m.queue.RunningJobs(); len(running) != 1 {
		t.Fatalf("%d jobs hold GPUs; the account is limited to 2 GPUs and the gang needs both", len(running))
	}
}

func TestArrayErrorNamesTheArray(t *testing.T) {
	m := newTestMaster(t)
	_, err := m.SubmitJob(adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "echo", Array: "5-1"})
	wantCode(t, err, codes.InvalidArgument)
	if !strings.Contains(err.Error(), "array") {
		t.Fatalf("error %q does not mention the array", err)
	}
}

// A gang held back by a drain has to survive the restart, and one that cannot must not leave its
// ranks in the queue.
func TestGangsAfterARestart(t *testing.T) {
	m := newTestMaster(t)
	old := time.Now().Add(-time.Hour)
	add := func(group string, states ...string) *scheduler.JobGroup {
		g := &scheduler.JobGroup{GroupID: group, NumNodes: len(states), State: "PENDING", CreatedAt: old}
		for i, state := range states {
			id := group + "-r" + itoa(i)
			g.JobIDs = append(g.JobIDs, id)
			if state == scheduler.StateQueued {
				if err := m.queue.Enqueue(&scheduler.Job{ID: id, GroupID: group, Requirement: "true"}); err != nil {
					t.Fatal(err)
				}
			}
		}
		return g
	}
	whole := add("whole", scheduler.StateQueued, scheduler.StateQueued)
	partial := add("partial", scheduler.StateQueued, "gone")
	restoreGroups(m.queue, []*scheduler.JobGroup{whole, partial}, func(*scheduler.JobGroup) error { return nil })

	pending := m.queue.PendingGroups()
	if len(pending) != 1 || pending[0].GroupID != "whole" {
		t.Fatalf("pending groups = %v, want only the complete one", pending)
	}
	if time.Since(pending[0].CreatedAt) > time.Minute {
		t.Error("the gang keeps its old creation time and would time out at once")
	}
	if job, ok := m.queue.GetJob("partial-r0"); ok && job.State == scheduler.StateQueued {
		t.Error("a rank of a gang that cannot start is still queued")
	}
}

func TestQueuedQuotaHoldsUnderConcurrentSubmits(t *testing.T) {
	for round := 0; round < 20; round++ {
		m := newTestMaster(t, teamAccounts)
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if i%2 == 0 {
					_, _ = m.SubmitJob(userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "echo"})
				} else {
					_, _ = m.SubmitDistributedJob(userCtx("alice"), &pb.SubmitDistributedJobRequest{CelRequirement: "true", Command: "echo", NumNodes: 1})
				}
			}()
		}
		wg.Wait()
		if n := len(m.queue.QueuedJobs()); n != 3 {
			t.Fatalf("round %d: %d jobs queued, the limit is 3", round, n)
		}
	}
}

// It would otherwise wait out the gang timeout and fail without saying why.
func TestGangLargerThanItsQuotaIsRefused(t *testing.T) {
	m := newTestMaster(t, teamAccounts)
	_, err := m.SubmitDistributedJob(userCtx("carol"), &pb.SubmitDistributedJobRequest{
		CelRequirement: "true", Command: "train", NumNodes: 3, GpusPerNode: 1})
	wantCode(t, err, codes.InvalidArgument)
}
