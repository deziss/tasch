package discovery

import (
	"bytes"
	"slices"
	"sync"

	"github.com/hashicorp/memberlist"
)

// roster is this node's own record of the live members. Memberlist hands out pointers to nodes that
// it goes on changing under a lock callers cannot take, but reports each change while holding it.
type roster struct {
	mu    sync.Mutex
	nodes map[string]*memberlist.Node // by name; never changed, only replaced
	away  []*memberlist.Node          // those that left, until takeAway
}

func (r *roster) put(node *memberlist.Node) {
	n := *node
	n.Addr, n.Meta = slices.Clone(node.Addr), bytes.Clone(node.Meta)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nodes == nil {
		r.nodes = map[string]*memberlist.Node{}
	}
	r.nodes[n.Name] = &n
}

func (r *roster) remove(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := r.nodes[name]; n != nil {
		r.away = append(slices.DeleteFunc(r.away, func(a *memberlist.Node) bool { return a.Name == name }), n)
		delete(r.nodes, name)
	}
}

func (r *roster) members() []*memberlist.Node {
	r.mu.Lock()
	defer r.mu.Unlock()
	nodes := make([]*memberlist.Node, 0, len(r.nodes))
	for _, n := range r.nodes {
		nodes = append(nodes, n)
	}
	return nodes
}

// takeAway returns the nodes that have left since the last call, including any that are back.
func (r *roster) takeAway() []*memberlist.Node {
	r.mu.Lock()
	defer r.mu.Unlock()
	away := r.away
	r.away = nil
	return away
}
