package daemon

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/ha"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/hashicorp/memberlist"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// nodeDisk stands in for the database, and counts the writes.
type nodeDisk struct {
	saved map[string]store.KnownNode
	saves int
	err   error
}

func (d *nodeDisk) save(nodes map[string]store.KnownNode) error {
	if d.err != nil {
		return d.err
	}
	d.saves++
	d.saved = maps.Clone(nodes)
	return nil
}

func rememberingMaster(t *testing.T, nodes ...*memberlist.Node) (*testMaster, *nodeDisk) {
	t.Helper()
	m := newTestMaster(t).withNodes(nodes...)
	d := &nodeDisk{}
	m.known.save = d.save
	return m, d
}

func (m *testMaster) nodeStates(t *testing.T) *pb.WorkerStatusResponse {
	t.Helper()
	resp, err := m.WorkerStatus(adminCtx(), &pb.WorkerStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (m *testMaster) forget(name string) codes.Code {
	_, err := m.ForgetNode(adminCtx(), &pb.ForgetNodeRequest{NodeName: name})
	return status.Code(err)
}

func TestANodeThatLeavesIsListedAsDown(t *testing.T) {
	// The master itself is a member without details, and never a worker.
	m, d := rememberingMaster(t, member("GPU-1", nodeAd(8, 16000, 2)), member("test-master", ""))
	seen := time.Now().Add(-time.Hour)
	m.lookAtNodes(seen)

	m.nodes = m.nodes[1:]
	m.lookAtNodes(seen.Add(time.Minute))

	resp := m.nodeStates(t)
	st := resp.NodeState["gpu-1"]
	if len(resp.NodeState) != 1 || st == nil || !st.Down || st.LastSeen != seen.Unix() {
		t.Fatalf("states = %v, want gpu-1 down since %d", resp.NodeState, seen.Unix())
	}
	if resp.WorkerNodes["gpu-1"] != nodeAd(8, 16000, 2) {
		t.Errorf("details = %q, want its last ones", resp.WorkerNodes["gpu-1"])
	}
	if got := d.saved["gpu-1"]; !got.LastSeen.Equal(seen) {
		t.Errorf("saved %v, want last seen %v", got, seen)
	}
}

func TestADownNodeIsNotUsedForPlacement(t *testing.T) {
	m, _ := rememberingMaster(t, member("node-1", nodeAd(8, 16000, 0)))
	m.lookAtNodes(time.Now())
	m.nodes = nil
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	schedulingTick(m.schedulerServer)
	if j, _ := m.queue.GetJob(id); j.State != scheduler.StateQueued {
		t.Errorf("the job is %s on %q", j.State, j.WorkerNode)
	}
}

func TestANodeThatReturnsIsUpWithItsNewDetails(t *testing.T) {
	m, d := rememberingMaster(t, member("node-1", nodeAd(8, 16000, 0)))
	now := time.Now()
	m.lookAtNodes(now)
	m.nodes = nil
	m.lookAtNodes(now.Add(time.Second))
	m.nodes = []*memberlist.Node{member("NODE-1", nodeAd(16, 32000, 4))}

	// Even before the master has looked.
	check := func() {
		t.Helper()
		resp := m.nodeStates(t)
		if st := resp.NodeState["node-1"]; len(resp.NodeState) != 1 || st == nil || st.Down || st.LastSeen != 0 {
			t.Errorf("states = %v, want only node-1, up", resp.NodeState)
		}
		if resp.WorkerNodes["node-1"] != nodeAd(16, 32000, 4) {
			t.Errorf("details = %q, want the new ones", resp.WorkerNodes["node-1"])
		}
	}
	check()
	m.lookAtNodes(now.Add(2 * time.Second))
	check()
	if got := d.saved["node-1"]; got.Details != nodeAd(16, 32000, 4) || !got.LastSeen.Equal(now.Add(2*time.Second)) {
		t.Errorf("saved %v", got)
	}
}

func TestNodesAreSavedOnChangeAndOtherwiseOnceAMinute(t *testing.T) {
	m, d := rememberingMaster(t, member("a", nodeAd(8, 16000, 0)), member("b", nodeAd(8, 16000, 0)))
	now := time.Now()
	look := func(after time.Duration, wantSaves int, what string) {
		t.Helper()
		m.lookAtNodes(now.Add(after))
		if d.saves != wantSaves {
			t.Errorf("%s: %d writes so far, want %d", what, d.saves, wantSaves)
		}
	}
	look(0, 1, "two nodes join")
	look(5*time.Second, 1, "nothing changed")
	look(59*time.Second, 1, "nothing changed")
	look(60*time.Second, 2, "a minute passed")
	m.nodes[0] = member("a", nodeAd(9, 16000, 0))
	look(61*time.Second, 3, "details changed")
	m.nodes = m.nodes[:1]
	look(62*time.Second, 4, "a node left")
	m.nodes = nil
	look(63*time.Second, 5, "the last node left")
	look(10*time.Minute, 5, "nobody is there to be seen")

	d.err = errors.New("disk full")
	m.nodes = []*memberlist.Node{member("c", nodeAd(8, 16000, 0))}
	look(11*time.Minute, 5, "the disk is full")
	d.err = nil
	look(11*time.Minute+5*time.Second, 6, "the disk works again")
	if _, ok := d.saved["c"]; !ok {
		t.Errorf("saved %v, want c", d.saved)
	}
}

func TestADownNodeIsDroppedAfterSevenDays(t *testing.T) {
	m, d := rememberingMaster(t, member("old", nodeAd(8, 16000, 0)))
	now := time.Now()
	m.lookAtNodes(now.Add(-7*24*time.Hour - time.Minute))
	m.nodes = []*memberlist.Node{member("recent", nodeAd(8, 16000, 0))}
	m.lookAtNodes(now.Add(-7*24*time.Hour + time.Hour))
	m.nodes = nil

	if resp := m.nodeStates(t); len(resp.NodeState) != 1 || !resp.NodeState["recent"].GetDown() {
		t.Errorf("states = %v, want only recent", resp.NodeState)
	}
	m.lookAtNodes(now)
	if _, ok := d.saved["old"]; ok || len(d.saved) != 1 {
		t.Errorf("saved %v, want only recent", d.saved)
	}
}

// A node that was up when the master stopped for longer than a week has just been seen, if it is there.
func TestALongStopDoesNotDropANodeThatIsBack(t *testing.T) {
	m, d := rememberingMaster(t, member("a", nodeAd(8, 16000, 0)))
	m.known.restore(map[string]store.KnownNode{"a": {LastSeen: time.Now().Add(-30 * 24 * time.Hour)}})
	m.lookAtNodes(time.Now())
	if _, ok := d.saved["a"]; !ok || m.nodeStates(t).NodeState["a"].GetDown() {
		t.Errorf("saved %v", d.saved)
	}
}

func TestAfterARestartMissingNodesAreDownSinceTheyWereSeen(t *testing.T) {
	seen := time.Now().Add(-2 * time.Hour)
	m, d := rememberingMaster(t, member("back", nodeAd(8, 16000, 0)))
	m.known.restore(map[string]store.KnownNode{
		"back":    {Details: "{}", LastSeen: seen},
		"missing": {Details: nodeAd(4, 8000, 1), LastSeen: seen},
	})
	m.lookAtNodes(time.Now())
	states := m.nodeStates(t).NodeState
	if states["back"].GetDown() || !states["missing"].GetDown() || states["missing"].GetLastSeen() != seen.Unix() {
		t.Errorf("states = %v, want only missing down, since %d", states, seen.Unix())
	}
	if !d.saved["missing"].LastSeen.Equal(seen) {
		t.Errorf("saved %v, want the real time it was last seen", d.saved["missing"])
	}
}

func TestForgetNode(t *testing.T) {
	m, d := rememberingMaster(t, member("up", nodeAd(8, 16000, 0)), member("gone", nodeAd(8, 16000, 0)))
	m.lookAtNodes(time.Now())
	m.nodes = m.nodes[:1]
	for _, name := range []string{"up", "gone"} {
		if err := m.state.Cordon(name, "broken", time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := m.ForgetNode(userCtx("alice"), &pb.ForgetNodeRequest{NodeName: "gone"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("as a user: %v", err)
	}
	for name, want := range map[string]codes.Code{
		"": codes.InvalidArgument, "up": codes.FailedPrecondition, "never-seen": codes.NotFound,
	} {
		if got := m.forget(name); got != want {
			t.Errorf("forget %q: %v, want %v", name, got, want)
		}
	}
	if !m.cordons.IsCordoned("up") || !m.cordons.IsCordoned("gone") {
		t.Error("a refused call removed a cordon")
	}

	// While it cannot be saved, the node stays: a restart would bring it back.
	d.err = errors.New("disk full")
	if got := m.forget("gone"); got != codes.Unavailable {
		t.Errorf("with a full disk: %v", got)
	}
	if !m.nodeStates(t).NodeState["gone"].GetDown() {
		t.Error("the node is no longer listed although that is not saved")
	}
	d.err = nil

	if got := m.forget("GONE"); got != codes.OK {
		t.Fatalf("forget: %v", got)
	}
	if _, listed := m.nodeStates(t).NodeState["gone"]; listed || m.cordons.IsCordoned("gone") {
		t.Errorf("still listed: %v, still cordoned: %v", listed, m.cordons.IsCordoned("gone"))
	}
	if _, saved := d.saved["gone"]; saved {
		t.Error("still saved")
	}
	if got := m.forget("gone"); got != codes.NotFound {
		t.Errorf("a second time: %v", got)
	}
}

// The node joins after the check that it is down and before it is forgotten.
func TestANodeThatReturnsWhileItIsForgottenIsKnownAgain(t *testing.T) {
	m, d := rememberingMaster(t, member("a", nodeAd(8, 16000, 0)))
	m.lookAtNodes(time.Now())
	m.nodes = nil
	m.lookAtNodes(time.Now())

	looked := make(chan struct{})
	m.known.save = func(nodes map[string]store.KnownNode) error {
		if _, ok := nodes["a"]; !ok && m.nodes == nil {
			m.nodes = []*memberlist.Node{member("a", nodeAd(8, 16000, 0))}
			// The join is noticed at once, but must not be undone by the save under way.
			go func() { m.lookAtNodes(time.Now()); close(looked) }()
			time.Sleep(20 * time.Millisecond)
		}
		return d.save(nodes)
	}
	if got := m.forget("a"); got != codes.OK {
		t.Fatalf("forget: %v", got)
	}
	<-looked
	if _, ok := d.saved["a"]; !ok {
		t.Error("the node is up but not saved")
	}
	if st := m.nodeStates(t).NodeState["a"]; st == nil || st.Down {
		t.Errorf("state = %v, want it up", st)
	}
	m.nodes = nil
	if !m.nodeStates(t).NodeState["a"].GetDown() {
		t.Error("when it leaves again it is not listed as down")
	}
}

func TestWorkerStatusReportsWhatIsAllocated(t *testing.T) {
	m := newTestMaster(t).withNodes(member("Node-1", nodeAd(8, 16000, 2)))
	if _, ok := m.gpuTracker.Allocate("node-1", "j", 1, 3, 4000, 2); !ok {
		t.Fatal("could not allocate")
	}
	st := m.nodeStates(t).NodeState["node-1"]
	if st.GpusAllocated != 1 || st.CpusAllocated != 3 || st.MemoryAllocatedMb != 4000 {
		t.Errorf("state = %v, want 1 GPU, 3 CPUs and 4000 MB", st)
	}
}

type followerState struct{ ha.Store }

func (followerState) IsLeader() bool     { return false }
func (followerState) LeaderHint() string { return "master-2" }

func TestOnlyTheLeaderForgetsNodes(t *testing.T) {
	m, _ := rememberingMaster(t, member("gone", nodeAd(8, 16000, 0)))
	m.lookAtNodes(time.Now())
	m.nodes = nil
	m.state = followerState{m.state}
	_, err := m.ForgetNode(adminCtx(), &pb.ForgetNodeRequest{NodeName: "gone"})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "not the leader; retry against master-2") {
		t.Errorf("got %v", err)
	}
}
