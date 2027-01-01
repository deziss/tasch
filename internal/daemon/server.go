package daemon

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/ha"
	"github.com/deziss/tasch/internal/jobindex"
	"github.com/deziss/tasch/internal/policy"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/discovery"
	"github.com/deziss/tasch/pkg/matchmaker"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/hashicorp/memberlist"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type schedulerServer struct {
	pb.UnimplementedSchedulerServiceServer
	disc      *discovery.NodeDiscovery
	queue     *scheduler.GlobalScheduler
	eval      *matchmaker.Evaluator
	bus       *dispatchBus
	fairshare *scheduler.FairshareCalculator
	store     *store.Store
	persist   *store.Writer
	index     *jobindex.Index // answers lists and counts
	cfg       *config.Config
	draining  *atomic.Bool
	ctx       context.Context

	// sendMu orders what workers are sent: a dispatch checks that its job should still run, and is
	// sent, in one step that a stop cannot come between. Never wait for the disk, for the other
	// masters or for the member list while holding it.
	sendMu sync.Mutex

	// quotaMu is held from checking a queued limit until the job is queued; see lockQuota.
	quotaMu sync.Mutex

	// Circuit breaker
	cb *circuitBreaker

	// GPU resource tracking
	gpuTracker *gpuTracker

	// state applies scheduler mutations, either locally or through replication.
	state ha.Store

	// raftNode is non-nil only when HA is enabled, for leadership reporting.
	raftNode *ha.Node

	// Nodes an operator has taken out of scheduling rotation.
	cordons *ha.Cordons

	// known remembers the worker nodes, so that one that is down can still be shown.
	known knownNodes

	// listMu is held from copying the cordons or reservations until they are saved, so that an
	// older copy never replaces a newer one.
	listMu sync.Mutex

	// Nodes held aside for a window of time.
	reservations *ha.Reservations

	// policy resolves partitions and account quotas. It is never nil; with neither configured
	// it admits everything, which is the behaviour that predates it.
	policy *policy.Policy

	// members reports the cluster's gossip membership. It is a field rather than a direct call
	// to disc so the scheduling paths can be exercised against a known set of nodes; every
	// caller goes through it, so there is no second path that skips the seam.
	members func() []*memberlist.Node

	// Jobs a worker has claimed since this master started, used to decide which jobs left
	// RUNNING by a restart were genuinely lost.
	adoptedMu sync.Mutex
	adopted   map[string]bool

	// Dispatch acknowledgement tracking
	dispatchPendingMu sync.Mutex
	dispatchPending   map[string]time.Time

	// lastTick is the UnixNano of the most recent scheduling cycle, read by /health.
	lastTick atomic.Int64

	logMu       sync.Mutex
	logStore    map[string][]*pb.LogMessage
	subMu       sync.Mutex
	logChannels map[string][]chan *pb.LogMessage
}

// clusterMembers reports the gossip membership, through the seam when one is installed.
func (s *schedulerServer) clusterMembers() []*memberlist.Node {
	if s.members != nil {
		return s.members()
	}
	return s.disc.Members()
}

// --- gRPC Handlers ---

func (s *schedulerServer) WorkerStatus(ctx context.Context, req *pb.WorkerStatusRequest) (*pb.WorkerStatusResponse, error) {
	// Named canonically, like everything else that is kept per node. A worker built from an older
	// binary still advertises its raw hostname, which on Windows is upper case.
	up, down := s.allNodes()
	nodes := make(map[string]string, len(up)+len(down))
	states := make(map[string]*pb.NodeSchedulingState, len(up)+len(down))
	usage := s.gpuTracker.usage()
	add := func(name, details string) *pb.NodeSchedulingState {
		nodes[name] = details
		// Report why a node is or is not taking work, so an idle cluster with a full queue is
		// diagnosable without reading the master's logs.
		states[name] = &pb.NodeSchedulingState{
			Cordoned:          s.cordons.IsCordoned(name),
			CordonReason:      s.cordons.Reason(name),
			CircuitBroken:     s.cb.IsBlocked(name),
			RunningJobs:       int32(len(s.queue.RunningJobsOnNode(name))),
			GpusAllocated:     int32(usage[name].gpus),
			CpusAllocated:     int32(usage[name].cpus),
			MemoryAllocatedMb: int32(usage[name].memMB),
		}
		return states[name]
	}
	for name, member := range up {
		add(name, string(member.Meta))
	}
	for name, node := range down {
		state := add(name, node.Details)
		state.Down, state.LastSeen = true, node.LastSeen.Unix()
	}
	return &pb.WorkerStatusResponse{WorkerNodes: nodes, NodeState: states}, nil
}

// ClusterStatus reports this master's role, so a client can find the one accepting writes.
func (s *schedulerServer) ClusterStatus(ctx context.Context, req *pb.ClusterStatusRequest) (*pb.ClusterStatusResponse, error) {
	resp := &pb.ClusterStatusResponse{
		IsLeader:  s.state.IsLeader(),
		HaEnabled: s.raftNode != nil,
		NodeId:    s.cfg.NodeName,
	}
	if s.raftNode == nil {
		// A single master is always the leader; there is nobody to defer to.
		resp.LeaderId = s.cfg.NodeName
		return resp, nil
	}

	resp.NodeId = s.cfg.HA.NodeID
	resp.LeaderId = s.raftNode.LeaderID()
	resp.LeaderAddress = s.raftNode.LeaderAddress()

	peers, err := s.raftNode.Peers()
	if err != nil {
		return resp, nil
	}
	for _, peer := range peers {
		resp.Members = append(resp.Members, &pb.ClusterMember{
			NodeId:   string(peer.ID),
			Address:  string(peer.Address),
			Leader:   string(peer.ID) == resp.LeaderId,
			Suffrage: peer.Suffrage.String(),
		})
	}
	return resp, nil
}

// leaderRedirect turns a replication failure into a gRPC error a client can act on.
//
// A write that reaches a follower must not be quietly dropped: the client is told which master
// to retry against, so a failover looks like a brief retry rather than a lost submission.
func leaderRedirect(s *schedulerServer, err error) error {
	var notLeader ha.ErrNotLeader
	if errors.As(err, &notLeader) {
		return status.Errorf(codes.FailedPrecondition,
			"this master is not the leader; retry against %s", notLeader.LeaderHint())
	}
	return status.Errorf(codes.Internal, "%v", err)
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
