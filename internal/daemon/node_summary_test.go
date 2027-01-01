package daemon

import (
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/hashicorp/memberlist"
	"google.golang.org/protobuf/proto"
)

func TestNodeSummary(t *testing.T) {
	m := newTestMaster(t).withNodes(
		member("gone", nodeAd(64, 64000, 8)), member("cordoned", nodeAd(32, 32000, 4)))
	m.lookAtNodes(time.Now())
	m.nodes = []*memberlist.Node{
		member("a", nodeAd(8, 16000, 2)), member("B", nodeAd(4, 8000, 0)),
		member("cordoned", nodeAd(32, 32000, 4)), member("blocked", nodeAd(16, 16000, 1)),
		member("test-master", ""),
	}
	for _, name := range []string{"cordoned", "gone"} {
		if err := m.state.Cordon(name, "x", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, job := range []string{"1", "2", "3", "4", "5", "6"} {
		m.cb.RecordFailure("blocked", job)
		m.cb.RecordFailure("cordoned", job) // counted once, as cordoned
	}
	m.gpuTracker.Allocate("a", "j1", 1, 3, 1000, 2)
	m.gpuTracker.Allocate("b", "j2", 0, 2, 500, 0)
	m.gpuTracker.Allocate("cordoned", "j3", 4, 32, 32000, 4)

	got := &pb.ClusterSummaryResponse{Queued: 7}
	m.nodeSummary(got)
	want := &pb.ClusterSummaryResponse{
		Queued: 7, NodesReady: 2, NodesCordoned: 1, NodesBlocked: 1, NodesDown: 1,
		GpusTotal: 2, GpusAllocated: 1, CpusTotal: 12, CpusAllocated: 5, MemoryTotalMb: 24000, MemoryAllocatedMb: 1500,
	}
	if !proto.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}
