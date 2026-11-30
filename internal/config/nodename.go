package config

import (
	"os"
	"strings"
)

// CanonicalNodeName is the single spelling a node is known by inside the cluster.
//
// Node names are used verbatim as the gossip identity, the key of the cordon registry, the key
// of the dispatch-bus subscription, the key of the per-node GPU/CPU/memory accounting, and the
// worker_node field written into every job's history. Windows returns the NETBIOS name in upper
// case (DESKTOP-7F3K2LM), Linux normally returns whatever /etc/hostname holds (lower case, often
// an FQDN) and macOS a lower-case short name. On a single-OS cluster that never surfaced; as soon
// as a Windows worker joined a Linux master it meant `tasch nodes cordon desktop-7f3k2lm`
// silently cordoned nothing, a rename turned a worker into a brand-new node with its old cordon
// orphaned, and any operator who typed the name in the wrong case addressed a node that did not
// exist.
//
// Lower case is the choice because it is what DNS names normalise to, what Kubernetes uses for
// node names, and what Linux hosts already produce, so existing clusters keep their names exactly
// as they are.
//
// The trailing dot of an FQDN is dropped and surrounding space is trimmed, because both appear in
// practice (`host.example.com.` from some resolvers, and whitespace from a copy-pasted
// node_name in a YAML file) and neither should produce a second identity for one machine.
func CanonicalNodeName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	// A trailing dot is the absolute-FQDN form, not a different host. Only one is removed, and
	// only at the end, so a name that legitimately contains dots keeps them.
	name = strings.TrimSuffix(name, ".")
	return name
}

// DefaultNodeName is the node name Tasch adopts when the configuration does not set one.
//
// It is hostname-derived, as before, but canonicalised on the way in so a Windows host does not
// seed the cluster with an upper-case identity that every later lookup has to remember to
// case-fold.
func DefaultNodeName() string {
	hostname, err := os.Hostname()
	if err != nil {
		return ""
	}
	return CanonicalNodeName(hostname)
}
