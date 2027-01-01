package daemon

import (
	"log/slog"
	"sync"
	"time"
)

// --- Circuit Breaker ---

type circuitBreaker struct {
	mu            sync.Mutex
	failures      map[string]int       // node → consecutive failures
	blocked       map[string]time.Time // node → blocked until
	lastFailedJob map[string]string    // node → last failed job ID
}

func newCircuitBreaker() *circuitBreaker {
	return &circuitBreaker{
		failures:      make(map[string]int),
		blocked:       make(map[string]time.Time),
		lastFailedJob: make(map[string]string),
	}
}

func (cb *circuitBreaker) RecordFailure(node string, jobID string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	// Canonicalised like every other per-node map: the breaker counts failures reported by a
	// worker whose name arrives one way and checks them against the gossip name, and counting
	// them under two keys means a node that fails everything is never blocked.
	node = canonicalNode(node)

	// If this is the same job that failed previously on this node, do not increment failures
	if cb.lastFailedJob[node] == jobID {
		return
	}
	cb.lastFailedJob[node] = jobID

	cb.failures[node]++
	if cb.failures[node] >= circuitBreakerThreshold {
		cb.blocked[node] = time.Now().Add(circuitBreakerBlockDuration)
		slog.Warn("node blocked by circuit breaker",
			"node", node, "consecutive_failures", cb.failures[node], "duration", circuitBreakerBlockDuration)
	}
}

func (cb *circuitBreaker) RecordSuccess(node string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	node = canonicalNode(node)
	delete(cb.failures, node)
	delete(cb.blocked, node)
	delete(cb.lastFailedJob, node)
}

func (cb *circuitBreaker) IsBlocked(node string) bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	node = canonicalNode(node)
	until, ok := cb.blocked[node]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(cb.blocked, node)
		delete(cb.failures, node)
		delete(cb.lastFailedJob, node)
		return false
	}
	return true
}

// Circuit breaker tuning. These were bare literals at the point of use.
const (
	circuitBreakerThreshold     = 3
	circuitBreakerBlockDuration = 5 * time.Minute
)
