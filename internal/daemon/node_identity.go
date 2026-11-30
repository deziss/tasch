package daemon

import "github.com/deziss/tasch/internal/config"

// canonicalNode is the key form for every per-node map in the daemon: the dispatch bus's
// subscriptions, the cordon registry, the circuit breaker's failure counts and the GPU/CPU/memory
// accounting.
//
// Those maps are keyed by a name that arrives from two directions at once. One is the worker's own
// gossip identity and its `WatchDispatch` subscription, which on Windows come from a NETBIOS host
// name in upper case. The other is a name an operator typed, or a name a master carried over from
// state written before this normalisation existed. Unnormalised, the two spellings describe the
// same machine, and the failure is silent and severe: a cordon that cordons nothing, a dispatch
// that finds no subscriber so the job sits PENDING forever, a circuit breaker that never counts
// the failures it was watching, and per-node resource limits that account against a phantom node
// while the real one oversubscribes.
//
// Canonicalising at the map boundary — the point where a name becomes a key — is what makes it
// impossible to forget at a call site. config.CanonicalNodeName is the single definition, shared
// with the worker's own identity so the two can never disagree.
func canonicalNode(name string) string {
	return config.CanonicalNodeName(name)
}
