package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// cordonRegistry tracks nodes an operator has taken out of scheduling rotation.
//
// There was previously no way to stop a node receiving work for maintenance. The only options
// were to kill the worker — which fails every job running on it — or to wait for the queue to
// drain on its own. This is the equivalent of `scontrol update state=DRAIN` or
// `kubectl cordon`.
//
// Cordoning is distinct from the circuit breaker: the breaker is automatic, temporary, and
// reacts to failures, whereas a cordon is deliberate and lasts until an operator lifts it.
type cordonRegistry struct {
	mu      sync.RWMutex
	entries map[string]cordonEntry
}

type cordonEntry struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

func newCordonRegistry() *cordonRegistry {
	return &cordonRegistry{entries: make(map[string]cordonEntry)}
}

// Cordon takes a node out of rotation. Cordoning an already-cordoned node updates its reason.
func (c *cordonRegistry) Cordon(node, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[node] = cordonEntry{Reason: reason, Since: time.Now()}
}

// Uncordon returns a node to rotation, reporting whether it had been cordoned.
func (c *cordonRegistry) Uncordon(node string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, was := c.entries[node]
	delete(c.entries, node)
	return was
}

// IsCordoned reports whether a node should be skipped when placing work.
func (c *cordonRegistry) IsCordoned(node string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.entries[node]
	return ok
}

// Reason returns why a node was cordoned, or "" if it is not.
func (c *cordonRegistry) Reason(node string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.entries[node].Reason
}

// Snapshot returns a copy of the registry, for persistence.
func (c *cordonRegistry) Snapshot() map[string]cordonEntry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]cordonEntry, len(c.entries))
	for node, entry := range c.entries {
		out[node] = entry
	}
	return out
}

// Restore replaces the registry from persisted state.
//
// Cordons must survive a master restart: a node taken out of service for maintenance that
// silently returns to rotation because the master was restarted is worse than no cordon at all.
func (c *cordonRegistry) Restore(entries map[string]cordonEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]cordonEntry, len(entries))
	for node, entry := range entries {
		c.entries[node] = entry
	}
}

// CordonNode takes a node out of scheduling rotation, or returns it to service.
//
// Cordoning stops new dispatches while letting the jobs already running finish. Draining
// additionally cancels them, which is what an operator wants before rebooting a machine.
func (s *schedulerServer) CordonNode(ctx context.Context, req *pb.CordonNodeRequest) (*pb.CordonNodeResponse, error) {
	if req.NodeName == "" {
		return nil, status.Error(codes.InvalidArgument, "node_name is required")
	}
	// Taking a node out of service affects everyone's work, not just the caller's.
	if auth.FromContext(ctx).Role != auth.RoleAdmin {
		return nil, status.Error(codes.PermissionDenied, "cordoning a node requires an admin principal")
	}

	if !req.Cordon {
		was, err := s.state.Uncordon(req.NodeName)
		if err != nil {
			return nil, leaderRedirect(s, err)
		}
		// The replicated log is the durable record under HA, but a single master still needs
		// its own copy on disk, or a cordon would not survive a restart.
		if err := s.persistCordons(); err != nil {
			return nil, err
		}
		msg := "node returned to service"
		if !was {
			msg = "node was not cordoned"
		}
		slog.Info("node uncordoned", "node", req.NodeName)
		return &pb.CordonNodeResponse{NodeName: req.NodeName, Cordoned: false, Message: msg}, nil
	}

	reason := req.Reason
	if reason == "" {
		reason = "cordoned by operator"
	}
	if err := s.state.Cordon(req.NodeName, reason, time.Now()); err != nil {
		return nil, leaderRedirect(s, err)
	}
	if err := s.persistCordons(); err != nil {
		return nil, err
	}
	slog.Warn("node cordoned", "node", req.NodeName, "reason", reason, "drain", req.Drain)

	var cancelled int32
	if req.Drain {
		for _, job := range s.queue.RunningJobsOnNode(req.NodeName) {
			job, ok, err := s.state.CancelFor(job.ID, "node "+req.NodeName+" was drained")
			if err != nil {
				return nil, leaderRedirect(s, err)
			}
			if ok {
				cancelled++
				s.stopAttempt(job)
				s.appendLog(job.ID, "WARN", fmt.Sprintf("Cancelled: node %s drained (%s)", req.NodeName, reason))
			}
		}
		slog.Warn("node drained", "node", req.NodeName, "jobs_cancelled", cancelled)
	}

	if err := s.confirmSaved(ctx, "node "+req.NodeName); err != nil {
		return nil, err
	}
	message := "node cordoned; running jobs will finish"
	if req.Drain {
		message = fmt.Sprintf("node drained; %d running job(s) cancelled", cancelled)
	}
	return &pb.CordonNodeResponse{
		NodeName: req.NodeName, Cordoned: true, JobsCancelled: cancelled, Message: message,
	}, nil
}

// persistCordons writes the cordon set so it survives a restart.
//
// With HA on the replicated log is already durable, but a single master still needs this.
func (s *schedulerServer) persistCordons() error {
	if s.store == nil {
		return nil
	}
	s.listMu.Lock()
	defer s.listMu.Unlock()
	encoded := make(map[string][]byte)
	for node, entry := range s.cordons.Snapshot() {
		data, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		encoded[node] = data
	}
	if err := s.store.SaveCordons(encoded); err != nil {
		slog.Error("could not persist cordons", "error", err)
		return status.Errorf(codes.Unavailable, "this takes effect now but could not be saved, so a restart would undo it: %v", err)
	}
	return nil
}
