package daemon

import pb "github.com/deziss/tasch/api/v1"

// usage returns what is allocated on each node, by canonical name.
func (gt *gpuTracker) usage() map[string]capacity {
	gt.mu.Lock()
	defer gt.mu.Unlock()
	used := make(map[string]capacity, len(gt.nodes))
	for name, node := range gt.nodes {
		used[name] = capacity{gpus: len(node.devices), cpus: node.cpus, memMB: node.memMB}
	}
	return used
}

// nodeSummary fills in the cluster's node counts and capacity. Every node is counted once, and the
// capacity, used or not, is that of the ready ones.
func (s *schedulerServer) nodeSummary(resp *pb.ClusterSummaryResponse) {
	up, down := s.allNodes()
	used := s.gpuTracker.usage()
	resp.NodesDown = int32(len(down))
	for name, member := range up {
		switch {
		case s.cordons.IsCordoned(name):
			resp.NodesCordoned++
			continue
		case s.cb.IsBlocked(name):
			resp.NodesBlocked++
			continue
		}
		resp.NodesReady++
		total := nodeCapacity(member)
		resp.GpusTotal += int32(total.gpus)
		resp.CpusTotal += int32(total.cpus)
		resp.MemoryTotalMb += int64(total.memMB)
		resp.GpusAllocated += int32(used[name].gpus)
		resp.CpusAllocated += int32(used[name].cpus)
		resp.MemoryAllocatedMb += int64(used[name].memMB)
	}
}
