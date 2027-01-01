package pki

import (
	"cmp"
	"context"
	"crypto/sha256"
	"net"
	"slices"
	"sync"
	"time"
)

// Node is a member of the cluster as the authority knows it.
type Node struct {
	Kind Kind
	Name string
	// DNSNames and IPs go into a master's certificate, for clients that connect by address.
	DNSNames []string
	IPs      []net.IP
	// Generation goes up each time the node joins. Certificates of earlier generations are refused.
	Generation uint64
	JoinedAt   time.Time
	RevokedAt  time.Time // zero unless revoked
	RevokedBy  string
}

// JoinToken is what is kept about a join token. The token itself is not.
type JoinToken struct {
	ID        string
	Hash      [sha256.Size]byte
	Node      Node // what the token is good for; only Kind, Name, DNSNames and IPs are set
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    time.Time // zero until used
}

// Store keeps nodes and join tokens. It must survive a restart: a node it has forgotten is refused.
// Times are arguments so that replicas applying the same command agree.
type Store interface {
	PutToken(ctx context.Context, t JoinToken) error
	// Token returns ErrNotFound if there is no such token.
	Token(ctx context.Context, id string) (JoinToken, error)
	// UseToken marks the token used and enrols its node, in one step: of two callers with the same
	// token, one gets ErrTokenUsed. It returns ErrNotFound if the token is gone.
	UseToken(ctx context.Context, id string, at time.Time) (Node, error)
	// Enroll records a node with a generation one higher than before, no longer revoked.
	Enroll(ctx context.Context, n Node, at time.Time) (Node, error)
	// Node returns ErrNotFound if the node never joined. Revocation is only as quick as this is up
	// to date.
	Node(ctx context.Context, kind Kind, name string) (Node, error)
	Nodes(ctx context.Context) ([]Node, error)
	// Revoke marks a node revoked and removes its unused tokens, in one step. It returns ErrNotFound
	// if there was neither a node nor a token.
	Revoke(ctx context.Context, kind Kind, name, by string, at time.Time) error
}

// Memory is a Store that forgets everything when the process ends.
type Memory struct {
	mu     sync.Mutex
	nodes  map[nodeKey]Node
	tokens map[string]JoinToken
}

type nodeKey struct {
	kind Kind
	name string
}

// NewMemory returns an empty store.
func NewMemory() *Memory {
	return &Memory{nodes: map[nodeKey]Node{}, tokens: map[string]JoinToken{}}
}

func cloneNode(n Node) Node {
	n.DNSNames, n.IPs = slices.Clone(n.DNSNames), slices.Clone(n.IPs)
	return n
}

// PutToken implements Store.
func (m *Memory) PutToken(_ context.Context, t JoinToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.Node = cloneNode(t.Node)
	m.tokens[t.ID] = t
	return nil
}

// Token implements Store.
func (m *Memory) Token(_ context.Context, id string) (JoinToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok {
		return JoinToken{}, ErrNotFound
	}
	t.Node = cloneNode(t.Node)
	return t, nil
}

// UseToken implements Store.
func (m *Memory) UseToken(_ context.Context, id string, at time.Time) (Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok {
		return Node{}, ErrNotFound
	}
	if !t.UsedAt.IsZero() {
		return Node{}, ErrTokenUsed
	}
	t.UsedAt = at
	m.tokens[id] = t
	return m.enroll(t.Node, at), nil
}

// Enroll implements Store.
func (m *Memory) Enroll(_ context.Context, n Node, at time.Time) (Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enroll(n, at), nil
}

func (m *Memory) enroll(n Node, at time.Time) Node {
	key := nodeKey{n.Kind, n.Name}
	n = cloneNode(n)
	n.Generation = m.nodes[key].Generation + 1
	n.JoinedAt, n.RevokedAt, n.RevokedBy = at, time.Time{}, ""
	m.nodes[key] = n
	return cloneNode(n)
}

// Node implements Store.
func (m *Memory) Node(_ context.Context, kind Kind, name string) (Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[nodeKey{kind, name}]
	if !ok {
		return Node{}, ErrNotFound
	}
	return cloneNode(n), nil
}

// Nodes implements Store, sorted by kind and name.
func (m *Memory) Nodes(context.Context) ([]Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Node, 0, len(m.nodes))
	for _, n := range m.nodes {
		out = append(out, cloneNode(n))
	}
	slices.SortFunc(out, func(a, b Node) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}

// Revoke implements Store.
func (m *Memory) Revoke(_ context.Context, kind Kind, name, by string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := false
	for id, t := range m.tokens {
		if t.Node.Kind == kind && t.Node.Name == name && t.UsedAt.IsZero() {
			delete(m.tokens, id)
			found = true
		}
	}
	if n, ok := m.nodes[nodeKey{kind, name}]; ok {
		found = true
		if n.RevokedAt.IsZero() {
			n.RevokedAt, n.RevokedBy = at, by
			m.nodes[nodeKey{kind, name}] = n
		}
	}
	if !found {
		return ErrNotFound
	}
	return nil
}
