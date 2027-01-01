package daemon

import (
	"fmt"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/ha"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/hashicorp/memberlist"
)

// gpuNodes are n nodes called n1, n2 and so on.
func gpuNodes(n, cores, memMB, gpus int) []*memberlist.Node {
	var nodes []*memberlist.Node
	for i := range n {
		nodes = append(nodes, member(fmt.Sprintf("n%d", i+1), nodeAd(cores, memMB, gpus)))
	}
	return nodes
}

func TestWaitingReason(t *testing.T) {
	use := func(m *testMaster, node string, gpus, cpus, memMB int) {
		m.gpuTracker.Allocate(node, "on-"+node, gpus, cpus, memMB, 8)
	}
	cordon := func(m *testMaster, nodes ...string) {
		for _, n := range nodes {
			m.cordons.Set(n, "x", time.Now())
		}
	}
	block := func(m *testMaster, node string) {
		for i := range 10 {
			m.cb.RecordFailure(node, fmt.Sprint(i))
		}
	}
	reserve := func(m *testMaster, node string) {
		m.reservations.Add(ha.Reservation{ID: node, Nodes: []string{node}, Start: time.Now().Add(-time.Hour), End: time.Now().Add(time.Hour)})
	}
	gpus := func(n int) scheduler.Job { return scheduler.Job{GPUsRequired: n} }

	for _, tc := range []struct {
		name  string
		nodes []*memberlist.Node
		setup func(m *testMaster)
		job   scheduler.Job
		want  string
	}{
		{"it can start now", gpuNodes(1, 8, 16000, 2), nil, gpus(2), ""},
		{"no nodes", []*memberlist.Node{member("test-master", "")}, nil, gpus(0), "no worker node is connected"},
		{"nothing matches", gpuNodes(2, 8, 16000, 2), nil, scheduler.Job{Requirement: `ad.os == "windows"`},
			"no node matches its requirements"},
		{"nothing in the partition", gpuNodes(2, 8, 16000, 2), nil, scheduler.Job{Partition: "big"},
			`no node in partition "big" matches its requirements`},
		{"too big for every node", gpuNodes(2, 8, 16000, 2), func(m *testMaster) { cordon(m, "n1") }, gpus(4),
			"2 nodes match, none has 4 GPUs"},
		{"too big for the only node", gpuNodes(1, 8, 16000, 2), nil, scheduler.Job{MemoryRequiredMB: 32000},
			"1 node matches, but it does not have 32000 MB of memory"},
		{"all cordoned", gpuNodes(2, 8, 16000, 2), func(m *testMaster) { cordon(m, "n1", "n2") }, gpus(1),
			"2 nodes match, but 2 are cordoned"},
		{"each held back differently", gpuNodes(3, 8, 16000, 2),
			func(m *testMaster) { cordon(m, "n1"); reserve(m, "n2"); block(m, "n3") }, gpus(1),
			"3 nodes match, but 1 is cordoned, 1 is reserved, 1 is blocked after repeated failures"},
		{"GPUs are scarce", gpuNodes(4, 8, 16000, 2), func(m *testMaster) {
			for _, n := range []string{"n1", "n2", "n3", "n4"} {
				use(m, n, 1, 1, 100)
			}
		}, scheduler.Job{GPUsRequired: 2, CPUsRequired: 2}, "4 nodes match, none has 2 free GPUs"},
		{"one GPU", gpuNodes(1, 8, 16000, 1), func(m *testMaster) { use(m, "n1", 1, 0, 0) }, gpus(1),
			"1 node matches, but it does not have 1 free GPU"},
		{"CPUs are scarce", gpuNodes(2, 8, 16000, 0), func(m *testMaster) { use(m, "n1", 0, 5, 0); use(m, "n2", 0, 8, 0) },
			scheduler.Job{CPUsRequired: 4}, "2 nodes match, none has 4 free CPUs"},
		{"memory is scarce", gpuNodes(2, 8, 16000, 0), func(m *testMaster) { use(m, "n1", 0, 1, 9000); use(m, "n2", 0, 1, 9000) },
			scheduler.Job{MemoryRequiredMB: 8000}, "2 nodes match, none has 8000 MB of free memory"},
		{"never both at once", gpuNodes(2, 8, 16000, 2), func(m *testMaster) { use(m, "n1", 2, 0, 0); use(m, "n2", 0, 8, 0) },
			scheduler.Job{GPUsRequired: 2, CPUsRequired: 4}, "2 nodes match, none has 2 free GPUs and 4 free CPUs at once"},
		{"some are cordoned, the others full", gpuNodes(3, 8, 16000, 2),
			func(m *testMaster) { cordon(m, "n1"); use(m, "n2", 2, 0, 0); use(m, "n3", 1, 0, 0) }, gpus(2),
			"3 nodes match, 1 is cordoned, none of the others has 2 free GPUs"},
		{"one left, and it is full", gpuNodes(2, 8, 16000, 2), func(m *testMaster) { cordon(m, "n1"); use(m, "n2", 2, 0, 0) }, gpus(2),
			"2 nodes match, 1 is cordoned, the other does not have 2 free GPUs"},
		{"draining", gpuNodes(1, 8, 16000, 2), func(m *testMaster) { m.draining.Store(true) }, gpus(0),
			"the master is shutting down and starts no more jobs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestMaster(t, func(c *config.Config) {
				c.Partitions = []config.PartitionConfig{{Name: "big", NodeSelector: "ad.cpu_cores >= 100"}}
			}).withNodes(tc.nodes...)
			if tc.setup != nil {
				tc.setup(m)
			}
			if tc.job.Requirement == "" {
				tc.job.Requirement = "true"
			}
			tc.job.ID, tc.job.EnvVars = "j", map[string]string{}
			job := tc.job
			if got := m.waitingReason(&job); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			// The reason must agree with what the scheduler does.
			for _, n := range tc.nodes {
				connectWorkers(t, m, n.Name)
			}
			if err := m.state.Enqueue(&job); err != nil {
				t.Fatal(err)
			}
			schedulingTick(m.schedulerServer)
			if j, _ := m.queue.GetJob("j"); (j.State == scheduler.StateQueued) != (tc.want != "") {
				t.Errorf("the scheduler left the job %s", j.State)
			}
		})
	}
}

// gang submits a distributed job and returns its first rank.
func (m *testMaster) gang(t *testing.T, user string, nodes, gpusPerNode int32) *scheduler.Job {
	t.Helper()
	resp, err := m.SubmitDistributedJob(userCtx(user), &pb.SubmitDistributedJobRequest{
		NumNodes: nodes, GpusPerNode: gpusPerNode, Command: "x", CelRequirement: "true",
	})
	if err != nil {
		t.Fatal(err)
	}
	job, ok := m.queue.GetJob(resp.JobIds[0])
	if !ok {
		t.Fatal("the rank is not queued")
	}
	return job
}

func TestWaitingReasonOfADistributedJob(t *testing.T) {
	m := newTestMaster(t).withNodes(gpuNodes(5, 8, 16000, 2)...)
	m.gpuTracker.Allocate("n1", "x", 2, 0, 0, 2)
	m.gpuTracker.Allocate("n2", "y", 2, 0, 0, 2)
	m.cordons.Set("n3", "x", time.Now())
	job := m.gang(t, "alice", 4, 2)
	check := func(want string) {
		t.Helper()
		if got := m.waitingReason(job); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}

	check("needs 4 nodes at once, 2 are free")
	m.cordons.Set("n4", "x", time.Now())
	check("needs 4 nodes at once, 1 is free")
	m.nodes = m.nodes[:3]
	check("needs 4 nodes at once, only 3 match")
	m.nodes = gpuNodes(5, 8, 16000, 2)
	m.cordons.Clear("n3")
	m.cordons.Clear("n4")
	m.gpuTracker.Release("x")
	check("")
}

// Each rank fits the account's quota alone, but they have to start together.
func TestWaitingReasonOfADistributedJobOverItsQuota(t *testing.T) {
	m := newTestMaster(t, func(c *config.Config) {
		c.Accounts = []config.AccountConfig{{Name: "small", MaxGPUs: 8, Users: []string{"alice"}}}
	}).withNodes(gpuNodes(5, 8, 16000, 2)...)
	m.startJob(t, m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", GpusRequired: 2}), "n1")
	job := m.gang(t, "alice", 4, 2)
	if got, want := m.waitingReason(job), "account small would exceed its quota of 8 GPUs (8 in use, 2 needed)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
