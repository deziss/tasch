package daemon

import (
	"sync"

	"github.com/deziss/tasch/pkg/scheduler"
)

// --- GPU Resource Tracker ---

// allocation records what one job holds on one node, including the physical GPU indices it
// was given.
type allocation struct {
	node    string
	devices []int // physical GPU indices, e.g. [2 3]
	cpus    int
	memMB   int
}

// nodeState is the per-node view of what is currently in use.
type nodeState struct {
	devices map[int]string // GPU index → job ID holding it
	cpus    int
	memMB   int
}

// gpuTracker tracks which resources each running job holds.
//
// Allocations are keyed by job ID rather than accumulated into per-node counters. That is what
// makes Release idempotent: releasing an unknown job is a no-op, so the several paths that can
// each end a job — completion, cancel, walltime kill, gang-sibling cancel, dispatch timeout,
// worker loss — can no longer double-release and drive a node's usage to zero while its jobs
// are still running.
//
// GPUs are tracked as individual device indices, not a count, so two jobs on the same node
// receive different physical devices.
type gpuTracker struct {
	mu    sync.Mutex
	nodes map[string]*nodeState
	byJob map[string]*allocation
}

func newGPUTracker() *gpuTracker {
	return &gpuTracker{
		nodes: make(map[string]*nodeState),
		byJob: make(map[string]*allocation),
	}
}

// nodeLocked returns the node's state, creating it if absent. Caller must hold gt.mu.
//
// Keyed by canonicalNode: this map is what stops two jobs being given the same GPU, so a node
// reaching it under two spellings would be two nodes as far as the accounting is concerned and
// both would be booked against the same hardware.
func (gt *gpuTracker) nodeLocked(node string) *nodeState {
	node = canonicalNode(node)
	ns, ok := gt.nodes[node]
	if !ok {
		ns = &nodeState{devices: make(map[int]string)}
		gt.nodes[node] = ns
	}
	return ns
}

// Allocate reserves resources for jobID on node and returns the GPU indices assigned to it.
//
// totalGPUs is the node's physical GPU count, needed to pick free device indices. Allocating a
// job that already holds resources returns its existing devices unchanged, so a re-dispatch
// cannot double-book. Returns false if the node cannot satisfy the GPU request.
func (gt *gpuTracker) Allocate(node, jobID string, gpus, cpus, memMB, totalGPUs int) ([]int, bool) {
	gt.mu.Lock()
	defer gt.mu.Unlock()

	if existing, ok := gt.byJob[jobID]; ok {
		return append([]int(nil), existing.devices...), true
	}

	ns := gt.nodeLocked(node)

	devices := make([]int, 0, gpus)
	for idx := 0; idx < totalGPUs && len(devices) < gpus; idx++ {
		if _, taken := ns.devices[idx]; !taken {
			devices = append(devices, idx)
		}
	}
	if len(devices) < gpus {
		if ns.cpus == 0 && ns.memMB == 0 && len(ns.devices) == 0 {
			delete(gt.nodes, canonicalNode(node))
		}
		return nil, false
	}

	for _, idx := range devices {
		ns.devices[idx] = jobID
	}
	ns.cpus += cpus
	ns.memMB += memMB

	// alloc.node is stored canonical so Release finds the same nodeState this allocation went
	// into, whatever spelling the caller used.
	gt.byJob[jobID] = &allocation{node: canonicalNode(node), devices: devices, cpus: cpus, memMB: memMB}
	return append([]int(nil), devices...), true
}

// Release frees everything jobID holds. Releasing a job that holds nothing is a no-op, which
// is what makes the several concurrent end-of-job paths safe to call unconditionally.
func (gt *gpuTracker) Release(jobID string) {
	gt.mu.Lock()
	defer gt.mu.Unlock()

	alloc, ok := gt.byJob[jobID]
	if !ok {
		return
	}
	delete(gt.byJob, jobID)

	ns, ok := gt.nodes[canonicalNode(alloc.node)]
	if !ok {
		return
	}
	for _, idx := range alloc.devices {
		if holder, taken := ns.devices[idx]; taken && holder == jobID {
			delete(ns.devices, idx)
		}
	}
	ns.cpus -= alloc.cpus
	if ns.cpus < 0 {
		ns.cpus = 0
	}
	ns.memMB -= alloc.memMB
	if ns.memMB < 0 {
		ns.memMB = 0
	}
	if len(ns.devices) == 0 && ns.cpus == 0 && ns.memMB == 0 {
		delete(gt.nodes, alloc.node)
	}
}

// Reconcile drops allocations for jobs that are no longer running and books any running job
// that has none, returning the counts of each.
//
// The tracker is in-memory only: a master restart resets it to empty while workers keep running
// their jobs, so the new master believes every node is idle and oversubscribes it. Nothing
// rebuilt the tracker from the authoritative set of running jobs, so any drift — from a restart
// or from a missed release — was permanent.
//
// totalGPUs reports a node's physical GPU count, used when re-booking a job whose device
// assignment was lost.
func (gt *gpuTracker) Reconcile(running []*scheduler.Job, totalGPUs func(node string) int) (dropped, rebooked int) {
	live := make(map[string]*scheduler.Job, len(running))
	for _, job := range running {
		if job.WorkerNode != "" {
			live[job.ID] = job
		}
	}

	gt.mu.Lock()
	stale := make([]string, 0)
	for jobID := range gt.byJob {
		if _, ok := live[jobID]; !ok {
			stale = append(stale, jobID)
		}
	}
	missing := make([]*scheduler.Job, 0)
	for jobID, job := range live {
		if _, ok := gt.byJob[jobID]; !ok {
			missing = append(missing, job)
		}
	}
	gt.mu.Unlock()

	for _, jobID := range stale {
		gt.Release(jobID)
		dropped++
	}
	for _, job := range missing {
		if _, ok := gt.Allocate(job.WorkerNode, job.ID, job.GPUsRequired, job.CPUsRequired, job.MemoryRequiredMB, totalGPUs(job.WorkerNode)); ok {
			rebooked++
		}
	}
	return dropped, rebooked
}

// UsageByNode returns the number of GPUs currently allocated on each node.
func (gt *gpuTracker) UsageByNode() map[string]int {
	gt.mu.Lock()
	defer gt.mu.Unlock()
	out := make(map[string]int, len(gt.nodes))
	for node, ns := range gt.nodes {
		out[node] = len(ns.devices)
	}
	return out
}

// DevicesFor returns the GPU indices held by jobID, or nil.
func (gt *gpuTracker) DevicesFor(jobID string) []int {
	gt.mu.Lock()
	defer gt.mu.Unlock()
	alloc, ok := gt.byJob[jobID]
	if !ok {
		return nil
	}
	return append([]int(nil), alloc.devices...)
}

func (gt *gpuTracker) AvailableGPUs(node string, total int) int {
	gt.mu.Lock()
	defer gt.mu.Unlock()
	if ns, ok := gt.nodes[canonicalNode(node)]; ok {
		return total - len(ns.devices)
	}
	return total
}

func (gt *gpuTracker) AvailableCPUs(node string, total int) int {
	gt.mu.Lock()
	defer gt.mu.Unlock()
	if ns, ok := gt.nodes[canonicalNode(node)]; ok {
		return total - ns.cpus
	}
	return total
}

func (gt *gpuTracker) AvailableMemory(node string, total int) int {
	gt.mu.Lock()
	defer gt.mu.Unlock()
	if ns, ok := gt.nodes[canonicalNode(node)]; ok {
		return total - ns.memMB
	}
	return total
}
