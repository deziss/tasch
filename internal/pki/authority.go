package pki

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/secret"
)

const (
	// Overlap is how long each step of a CA rotation lasts. Within it every node that is running
	// renews at least once, and so learns about the new CA before it is used and stops needing the
	// old one before it is dropped.
	Overlap = Lifetime + time.Hour

	// rotateBefore is how long before its expiry a CA is replaced without being asked.
	rotateBefore = 365 * 24 * time.Hour

	defaultJoinTTL = 15 * time.Minute
	maxJoinTTL     = 24 * time.Hour
)

// CAStore keeps the authority's state, which includes its private key: whoever reads it can
// impersonate every node.
type CAStore interface {
	// Load returns an error matching os.ErrNotExist if nothing was ever saved.
	Load() ([]byte, error)
	// Save replaces the state completely or not at all.
	Save(state []byte) error
}

// FileCAStore keeps the state in one file with mode 0600, or encrypted with DPAPI on Windows.
type FileCAStore string

// Load implements CAStore.
func (f FileCAStore) Load() ([]byte, error) { return secret.ReadFile(string(f)) }

// Save implements CAStore.
func (f FileCAStore) Save(state []byte) error { return secret.WriteFile(string(f), state) }

// authority is one CA. Key is empty for one that is only still trusted.
type authority struct {
	Cert []byte `json:"cert"`
	Key  []byte `json:"key,omitempty"`

	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// caState is what a CAStore holds. At most one of Next and Previous is set.
type caState struct {
	Domain    string     `json:"trust_domain"`
	Active    *authority `json:"active"`
	Next      *authority `json:"next,omitempty"`     // trusted, but not signing yet
	Previous  *authority `json:"previous,omitempty"` // trusted, but not signing any more
	ChangedAt time.Time  `json:"changed_at"`         // when the current step of a rotation began
}

func (s *caState) trusted() []*authority {
	out := []*authority{s.Active}
	if s.Next != nil {
		out = append(out, s.Next)
	}
	if s.Previous != nil {
		out = append(out, s.Previous)
	}
	return out
}

// Options adjust an Authority.
type Options struct {
	// TrustDomain names the cluster in certificates; "tasch" by default. It is fixed when the
	// authority is created.
	TrustDomain string
	Now         func() time.Time
}

// Authority issues, renews and revokes node certificates. It is safe for concurrent use.
type Authority struct {
	ca    CAStore
	store Store
	now   func() time.Time

	mu    sync.RWMutex
	state *caState
}

// OpenAuthority loads the certificate authority, or creates one on first use. Only a missing state
// leads to a new one; replacing a damaged or unreadable one would lock out every node.
func OpenAuthority(ca CAStore, store Store, opts Options) (*Authority, error) {
	a := &Authority{ca: ca, store: store, now: opts.Now}
	if a.now == nil {
		a.now = time.Now
	}
	if opts.TrustDomain == "" {
		opts.TrustDomain = "tasch"
	}
	if !domainName.MatchString(opts.TrustDomain) {
		return nil, fmt.Errorf("trust domain %q must be lower case letters, digits, dots and dashes", opts.TrustDomain)
	}
	err := a.Reload()
	if errors.Is(err, os.ErrNotExist) {
		first, err := generate(opts.TrustDomain, a.now())
		if err != nil {
			return nil, err
		}
		return a, a.save(&caState{Domain: opts.TrustDomain, Active: first, ChangedAt: a.now()})
	}
	if err != nil {
		return nil, err
	}
	if a.state.Domain != opts.TrustDomain {
		return nil, fmt.Errorf("the certificate authority belongs to trust domain %q, not %q", a.state.Domain, opts.TrustDomain)
	}
	return a, nil
}

func generate(domain string, now time.Time) (*authority, error) {
	cert, key, err := newCA(domain, now)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return &authority{Cert: cert.Raw, Key: der, cert: cert, key: key}, nil
}

// Reload reads the state again, for a master whose authority another master has rotated.
func (a *Authority) Reload() error {
	data, err := a.ca.Load()
	if err != nil {
		return fmt.Errorf("the certificate authority cannot be read: %w", err)
	}
	var s caState
	if json.Unmarshal(data, &s) != nil || s.Active == nil {
		return errors.New("the certificate authority's state is damaged; restore it from a backup")
	}
	for _, c := range s.trusted() {
		if c.cert, err = x509.ParseCertificate(c.Cert); err != nil {
			return fmt.Errorf("the certificate authority's state is damaged: %w", err)
		}
		if c == s.Previous {
			continue
		}
		if c.key, err = x509.ParseECPrivateKey(c.Key); err != nil || !c.key.PublicKey.Equal(c.cert.PublicKey) {
			return errors.New("the certificate authority's key does not belong to its certificate")
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state = &s
	return nil
}

// save stores a state and only then uses it, so a crash cannot leave certificates nobody trusts.
func (a *Authority) save(s *caState) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := a.ca.Save(data); err != nil {
		return fmt.Errorf("the certificate authority cannot be saved: %w", err)
	}
	a.state = s
	return nil
}

func (a *Authority) current() *caState {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.state
}

// TrustDomain returns the cluster's name in certificates.
func (a *Authority) TrustDomain() string { return a.current().Domain }

// Bundle returns the CA certificates to trust now, the one that signs first.
func (a *Authority) Bundle() []*x509.Certificate {
	var out []*x509.Certificate
	for _, c := range a.current().trusted() {
		out = append(out, c.cert)
	}
	return out
}

// Rotate starts replacing the CA. Advance does the rest over the next two Overlaps, and no node has
// to join again. It does not help against a stolen CA key, which stays trusted meanwhile; for that,
// delete the authority's state and let every node join again.
func (a *Authority) Rotate() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Next != nil || a.state.Previous != nil {
		return errors.New("the certificate authority is already being rotated")
	}
	return a.startRotation()
}

func (a *Authority) startRotation() error {
	next, err := generate(a.state.Domain, a.now())
	if err != nil {
		return err
	}
	s := *a.state
	s.Next, s.ChangedAt = next, a.now()
	return a.save(&s)
}

// Advance takes the next step of a rotation once it is due, and starts one when the CA gets old. It
// reports whether anything changed. With several masters, only the leader calls it.
func (a *Authority) Advance() (changed bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now, s := a.now(), *a.state
	due := now.Sub(s.ChangedAt) >= Overlap
	switch {
	case s.Next != nil && due:
		// The old key is dropped here: nothing needs it any more.
		s.Previous = &authority{Cert: s.Active.Cert, cert: s.Active.cert}
		s.Active, s.Next, s.ChangedAt = s.Next, nil, now
	case s.Previous != nil && due:
		s.Previous, s.ChangedAt = nil, now
	case s.Next == nil && s.Previous == nil && s.Active.cert.NotAfter.Sub(now) < rotateBefore:
		return true, a.startRotation()
	default:
		return false, nil
	}
	return true, a.save(&s)
}

const joinPrefix = "tasch-join_"

var encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// parsedToken is a join token taken apart: tasch-join_<id>_<secret>_<fingerprint>[.<fingerprint>].
type parsedToken struct {
	id   string
	hash [sha256.Size]byte
	pins []string
}

func parseToken(raw string) (parsedToken, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(raw), joinPrefix)
	parts := strings.Split(rest, "_")
	if !ok || len(raw) > 512 || len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return parsedToken{}, ErrBadToken
	}
	pins := strings.Split(parts[2], ".")
	for _, p := range pins {
		if b, err := hex.DecodeString(p); err != nil || len(b) != sha256.Size {
			return parsedToken{}, ErrBadToken
		}
	}
	return parsedToken{id: parts[0], hash: sha256.Sum256([]byte(parts[0] + "_" + parts[1])), pins: pins}, nil
}

// JoinRequest describes the node a join token is for.
type JoinRequest struct {
	Kind Kind
	Node string
	// DNSNames and IPs are for masters only.
	DNSNames []string
	IPs      []net.IP
	// TTL is 15 minutes by default and at most a day.
	TTL       time.Duration
	CreatedBy string
}

// CreateJoinToken returns a token that lets one node join once, under one name. Creating tokens means
// deciding who is part of the cluster, so the RPC must be for cluster-wide admins only.
func (a *Authority) CreateJoinToken(ctx context.Context, r JoinRequest) (string, JoinToken, error) {
	node, err := newNode(r.Kind, r.Node, r.DNSNames, r.IPs)
	if err != nil {
		return "", JoinToken{}, err
	}
	if r.TTL == 0 {
		r.TTL = defaultJoinTTL
	}
	if r.TTL < 0 || r.TTL > maxJoinTTL {
		return "", JoinToken{}, fmt.Errorf("a join token can last at most %s", maxJoinTTL)
	}
	var id [8]byte
	var random [32]byte
	rand.Read(id[:])     //nolint:errcheck // never fails; it ends the process instead
	rand.Read(random[:]) //nolint:errcheck // likewise
	// Every trusted CA is named, because the master's own certificate may still be from the last one.
	var pins []string
	for _, c := range a.Bundle() {
		pins = append(pins, Fingerprint(c))
	}
	raw := joinPrefix + hex.EncodeToString(id[:]) + "_" + encoding.EncodeToString(random[:]) + "_" + strings.Join(pins, ".")
	parsed, err := parseToken(raw)
	if err != nil {
		return "", JoinToken{}, err
	}
	now := a.now()
	t := JoinToken{ID: parsed.id, Hash: parsed.hash, Node: node, CreatedBy: r.CreatedBy, CreatedAt: now, ExpiresAt: now.Add(r.TTL)}
	if err := a.store.PutToken(ctx, t); err != nil {
		return "", JoinToken{}, err
	}
	return raw, t, nil
}

func newNode(kind Kind, name string, dns []string, ips []net.IP) (Node, error) {
	if !kind.valid() {
		return Node{}, fmt.Errorf("unknown kind of node %q", kind)
	}
	name = config.CanonicalNodeName(name)
	if !nodeName.MatchString(name) {
		return Node{}, fmt.Errorf(badNodeName, name)
	}
	if kind != KindMaster && len(dns)+len(ips) > 0 {
		return Node{}, errors.New("only masters have addresses in their certificate")
	}
	return Node{Kind: kind, Name: name, DNSNames: dns, IPs: ips}, nil
}

// Issued is a certificate and the CAs to trust from now on, all DER.
type Issued struct {
	Cert   []byte
	Bundle [][]byte
}

// Join exchanges a join token and a certificate request for a certificate. The token is used up even
// if the answer gets lost on the way.
func (a *Authority) Join(ctx context.Context, token string, csr []byte) (*Issued, error) {
	parsed, err := parseToken(token)
	if err != nil {
		return nil, err
	}
	t, err := a.store.Token(ctx, parsed.id)
	known := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if subtle.ConstantTimeCompare(parsed.hash[:], t.Hash[:]) != 1 || !known {
		return nil, ErrBadToken
	}
	now := a.now()
	if !t.UsedAt.IsZero() {
		return nil, ErrTokenUsed
	}
	if !now.Before(t.ExpiresAt) {
		return nil, ErrTokenExpired
	}
	// Before the token is used, so that a mistake does not cost it.
	pub, err := checkRequest(csr, a.TrustDomain(), t.Node.Kind, t.Node.Name)
	if err != nil {
		return nil, err
	}
	node, err := a.store.UseToken(ctx, t.ID, now)
	if errors.Is(err, ErrNotFound) { // revoked since it was read
		return nil, ErrBadToken
	}
	if err != nil {
		return nil, err
	}
	return a.issue(node, pub, now)
}

// Enroll gives a certificate to a node without a token. It is for the master's own certificate: the
// caller already holds the CA key. It must not be reachable from the network.
func (a *Authority) Enroll(ctx context.Context, kind Kind, name string, dns []string, ips []net.IP) (*Credential, error) {
	node, err := newNode(kind, name, dns, ips)
	if err != nil {
		return nil, err
	}
	key, csr, err := newRequest(a.TrustDomain(), node.Kind, node.Name)
	if err != nil {
		return nil, err
	}
	pub, err := checkRequest(csr, a.TrustDomain(), node.Kind, node.Name)
	if err != nil {
		return nil, err
	}
	now := a.now()
	if node, err = a.store.Enroll(ctx, node, now); err != nil {
		return nil, err
	}
	issued, err := a.issue(node, pub, now)
	if err != nil {
		return nil, err
	}
	return newCredential(a.TrustDomain(), node.Kind, node.Name, key, issued, a.now)
}

// Renew replaces a certificate before it expires. cert must be the one the caller proved to hold in
// the TLS handshake of this request; everything in it is checked again. Revoked nodes are refused.
func (a *Authority) Renew(ctx context.Context, cert *x509.Certificate, csr []byte) (*Issued, error) {
	peer, err := a.Verifier().Verify(ctx, cert, KindMaster, KindWorker)
	if err != nil {
		return nil, err
	}
	pub, err := checkRequest(csr, a.TrustDomain(), peer.Kind, peer.Node)
	if err != nil {
		return nil, err
	}
	node, err := a.store.Node(ctx, peer.Kind, peer.Node)
	if err != nil {
		return nil, err
	}
	// Otherwise a node joining again under this name just now would hand its generation to the
	// holder of the old certificate.
	node.Generation = peer.Generation
	return a.issue(node, pub, a.now())
}

func (a *Authority) issue(n Node, pub *ecdsa.PublicKey, now time.Time) (*Issued, error) {
	s := a.current()
	der, err := signNode(s.Active.cert, s.Active.key, s.Domain, n, pub, now)
	if err != nil {
		return nil, err
	}
	out := &Issued{Cert: der}
	for _, c := range s.trusted() {
		out.Bundle = append(out.Bundle, c.Cert)
	}
	return out, nil
}

// Revoke shuts a node out: its certificate, its renewals and its unused join tokens. A new join token
// created afterwards lets it back in. The caller must also close the node's open streams.
func (a *Authority) Revoke(ctx context.Context, kind Kind, name, by string) error {
	return a.store.Revoke(ctx, kind, config.CanonicalNodeName(name), by, a.now())
}

// Nodes lists every node that ever joined.
func (a *Authority) Nodes(ctx context.Context) ([]Node, error) { return a.store.Nodes(ctx) }

// Verifier checks certificates against the CAs trusted now and the nodes revoked so far.
func (a *Authority) Verifier() *Verifier {
	return &Verifier{domain: a.TrustDomain(), roots: a.Bundle, now: a.now, member: func(ctx context.Context, p *Peer) error {
		n, err := a.store.Node(ctx, p.Kind, p.Node)
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w: %s %s never joined", ErrBadCert, p.Kind, p.Node)
		}
		if err != nil {
			return fmt.Errorf("cannot check whether %s %s is revoked: %w", p.Kind, p.Node, err)
		}
		if !n.RevokedAt.IsZero() || n.Generation != p.Generation {
			return ErrRevoked
		}
		return nil
	}}
}
