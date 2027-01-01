package daemon

import (
	"testing"

	pb "github.com/deziss/tasch/api/v1"
)

// An agent must not take a node that is down for one that has room.
func TestMCPSaysWhichNodesAreDown(t *testing.T) {
	got := nodesObject(&pb.WorkerStatusResponse{
		WorkerNodes: map[string]string{"a": "{}", "b": "{}"},
		NodeState:   map[string]*pb.NodeSchedulingState{"a": {CpusAllocated: 3}, "b": {Down: true, LastSeen: 1_800_000_000}},
	}, 10)
	nodes := got["nodes"].([]any)
	a, b := nodes[0].(map[string]any), nodes[1].(map[string]any)
	if a["down"] != false || a["cpusAllocated"] != int32(3) {
		t.Errorf("a = %v", a)
	}
	if b["down"] != true || b["lastSeen"] != int64(1_800_000_000) {
		t.Errorf("b = %v", b)
	}
}
