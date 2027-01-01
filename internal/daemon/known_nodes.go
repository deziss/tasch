package daemon

import (
	"context"
	"log/slog"
	"maps"
	"sync"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/store"
	"github.com/hashicorp/memberlist"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// downNodeMaxAge is how long a node that is down stays listed after it was last seen.
	downNodeMaxAge = 7 * 24 * time.Hour

	// nodeLookInterval is how often the master looks who is there. Nodes that join or leave are
	// noticed at once; this finds changed details, and keeps the time last seen accurate.
	nodeLookInterval = 5 * time.Second

	// lastSeenSaveInterval is how often the times last seen are saved if nothing else changed.
	lastSeenSaveInterval = time.Minute
)

// knownNodes remembers the worker nodes this master has seen. It is for display only: work is placed
// on the cluster's live members. The zero value is empty and saves nothing.
type knownNodes struct {
	save func(map[string]store.KnownNode) error // may be nil
	wake chan struct{}

	// lookMu is held from reading the member list until the result is saved, so that an older view
	// never replaces a newer one. It may wait for the disk; take it before mu.
	lookMu  sync.Mutex
	up      map[string]bool // at the last look
	unsaved bool
	savedAt time.Time

	mu    sync.Mutex
	nodes map[string]store.KnownNode // by canonical name; replaced, never changed
}

// restore sets what an earlier run saved. Call it before the first look.
func (k *knownNodes) restore(saved map[string]store.KnownNode) { k.set(saved) }

func (k *knownNodes) set(nodes map[string]store.KnownNode) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.nodes = nodes
}

// all returns the nodes, which the caller must not change.
func (k *knownNodes) all() map[string]store.KnownNode {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.nodes
}

// changed asks for a look now. It never blocks, as memberlist calls it while holding its lock.
func (k *knownNodes) changed() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

func (k *knownNodes) write(nodes map[string]store.KnownNode) error {
	if k.save == nil {
		return nil
	}
	return k.save(nodes)
}

// watchNodes keeps the known nodes up to date until ctx ends.
func (s *schedulerServer) watchNodes(ctx context.Context) {
	ticker := time.NewTicker(nodeLookInterval)
	defer ticker.Stop()
	for {
		s.lookAtNodes(time.Now())
		select {
		case <-s.known.wake:
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// lookAtNodes records who is there now, and saves it if that is due.
func (s *schedulerServer) lookAtNodes(now time.Time) {
	k := &s.known
	k.lookMu.Lock()
	defer k.lookMu.Unlock()

	members := s.workerMembers()
	nodes := make(map[string]store.KnownNode)
	maps.Copy(nodes, k.all())
	up := make(map[string]bool, len(members))
	for name, member := range members {
		up[name] = true
		details := string(member.Meta)
		if !k.up[name] || nodes[name].Details != details {
			k.unsaved = true
		}
		nodes[name] = store.KnownNode{Details: details, LastSeen: now}
	}
	for name := range k.up {
		if !up[name] {
			k.unsaved = true
		}
	}
	for name, node := range nodes {
		if !up[name] && now.Sub(node.LastSeen) > downNodeMaxAge {
			delete(nodes, name)
			k.unsaved = true
		}
	}
	k.up = up
	k.set(nodes)

	if !k.unsaved && (len(up) == 0 || now.Sub(k.savedAt) < lastSeenSaveInterval) {
		return
	}
	if err := k.write(nodes); err != nil {
		k.unsaved = true
		slog.Error("could not save the known nodes, trying again", "error", err)
		return
	}
	k.unsaved, k.savedAt = false, now
}

// workerMembers returns the live worker nodes by canonical name. Masters are members without details.
func (s *schedulerServer) workerMembers() map[string]*memberlist.Node {
	workers := make(map[string]*memberlist.Node)
	for _, member := range s.clusterMembers() {
		if len(member.Meta) > 0 {
			workers[canonicalNode(member.Name)] = member
		}
	}
	return workers
}

// allNodes returns the live worker nodes, and the known ones that are down.
func (s *schedulerServer) allNodes() (up map[string]*memberlist.Node, down map[string]store.KnownNode) {
	// In this order, a node that joins meanwhile is not taken for one that is down.
	known := s.known.all()
	up = s.workerMembers()

	down = make(map[string]store.KnownNode)
	for name, node := range known {
		if up[name] == nil && time.Since(node.LastSeen) <= downNodeMaxAge {
			down[name] = node
		}
	}
	return up, down
}

// ForgetNode removes a node that is down from the list, and its cordon.
//
// If the node returns meanwhile, that counts as returning afterwards: it is listed again, without
// its cordon.
func (s *schedulerServer) ForgetNode(ctx context.Context, req *pb.ForgetNodeRequest) (*pb.ForgetNodeResponse, error) {
	if auth.FromContext(ctx).Role != auth.RoleAdmin {
		return nil, status.Error(codes.PermissionDenied, "forgetting a node requires an admin principal")
	}
	name := canonicalNode(req.NodeName)
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "node_name is required")
	}
	if !s.state.IsLeader() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"this master is not the leader; retry against %s", s.state.LeaderHint())
	}

	k := &s.known
	k.lookMu.Lock()
	defer k.lookMu.Unlock()
	up, down := s.allNodes()
	if up[name] != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "node %s is up; only a node that is down can be forgotten", name)
	}
	if _, ok := down[name]; !ok {
		return nil, status.Errorf(codes.NotFound, "no node named %s is known", name)
	}

	// The cordon goes first. If anything fails after that, the node is still listed, so the call can
	// simply be repeated.
	if _, err := s.state.Uncordon(name); err != nil {
		return nil, leaderRedirect(s, err)
	}
	if err := s.persistCordons(); err != nil {
		return nil, err
	}
	nodes := maps.Clone(k.all())
	delete(nodes, name)
	if err := k.write(nodes); err != nil {
		slog.Error("could not save that a node was forgotten", "node", name, "error", err)
		return nil, status.Errorf(codes.Unavailable, "node %s is still listed, as the change could not be saved: %v", name, err)
	}
	k.set(nodes)
	delete(k.up, name) // so that a return is noticed as a change
	slog.Info("node forgotten", "node", name, "by", auth.FromContext(ctx).Name)
	return &pb.ForgetNodeResponse{}, nil
}
