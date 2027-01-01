package pki

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/secret"
)

// Credential is a node's own certificate and key, and the CAs it trusts. TLS settings made from it
// follow every renewal. It is safe for concurrent use.
type Credential struct {
	domain string
	kind   Kind
	node   string
	now    func() time.Time

	mu    sync.RWMutex
	path  string
	tls   *tls.Certificate
	roots []*x509.Certificate
}

// newCredential checks that what was issued is what was asked for.
func newCredential(domain string, kind Kind, node string, key *ecdsa.PrivateKey, issued *Issued, now func() time.Time) (*Credential, error) {
	if now == nil {
		now = time.Now
	}
	c := &Credential{domain: domain, kind: kind, node: node, now: now}
	if err := c.install(key, issued); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Credential) install(key *ecdsa.PrivateKey, issued *Issued) error {
	leaf, err := x509.ParseCertificate(issued.Cert)
	if err != nil {
		return err
	}
	var roots []*x509.Certificate
	for _, der := range issued.Bundle {
		ca, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		roots = append(roots, ca)
	}
	if !key.PublicKey.Equal(leaf.PublicKey) {
		return errors.New("the certificate received is for another key")
	}
	v := &Verifier{domain: c.domain, now: c.now, roots: func() []*x509.Certificate { return roots }}
	peer, err := v.Verify(context.Background(), leaf, c.kind)
	if err != nil {
		return fmt.Errorf("the certificate received cannot be used: %w", err)
	}
	if peer.Node != c.node {
		return fmt.Errorf("the certificate received is for %s, not %s", peer.Node, c.node)
	}
	// The CA is sent along so that a joining node can compare its fingerprint.
	chain := [][]byte{leaf.Raw}
	for _, ca := range roots {
		if leaf.CheckSignatureFrom(ca) == nil {
			chain = append(chain, ca.Raw)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.path != "" {
		// Saved first: after a crash the node must not be left with a certificate it has lost.
		if err := save(c.path, c, key, issued); err != nil {
			return err
		}
	}
	c.tls, c.roots = &tls.Certificate{Certificate: chain, PrivateKey: key, Leaf: leaf}, roots
	return nil
}

type credentialFile struct {
	Domain string   `json:"trust_domain"`
	Kind   Kind     `json:"kind"`
	Node   string   `json:"node"`
	Key    []byte   `json:"key"`
	Cert   []byte   `json:"cert"`
	Bundle [][]byte `json:"bundle"`
}

func save(path string, c *Credential, key *ecdsa.PrivateKey, issued *Issued) error {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	data, err := json.Marshal(credentialFile{c.domain, c.kind, c.node, der, issued.Cert, issued.Bundle})
	if err != nil {
		return err
	}
	return secret.WriteFile(path, data)
}

// SaveTo stores the credential in a file with mode 0600, or encrypted with DPAPI on Windows, and
// keeps the file up to date on every renewal.
func (c *Credential) SaveTo(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	issued := &Issued{Cert: c.tls.Leaf.Raw}
	for _, r := range c.roots {
		issued.Bundle = append(issued.Bundle, r.Raw)
	}
	if err := save(path, c, c.tls.PrivateKey.(*ecdsa.PrivateKey), issued); err != nil {
		return err
	}
	c.path = path
	return nil
}

// LoadCredential reads what SaveTo stored. An error matching os.ErrNotExist means the node never
// joined. One matching ErrBadCert usually means that the certificate expired while the node was off;
// both need a join token.
func LoadCredential(path string, now func() time.Time) (*Credential, error) {
	data, err := secret.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f credentialFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", path, err)
	}
	key, err := x509.ParseECPrivateKey(f.Key)
	if err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", path, err)
	}
	c, err := newCredential(f.Domain, f.Kind, f.Node, key, &Issued{Cert: f.Cert, Bundle: f.Bundle}, now)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.path = path
	return c, nil
}

// Join makes a key, has send exchange the token and the request for a certificate, and checks the
// answer. send is an RPC over a connection made with JoinTLS. The key never leaves the node.
func Join(ctx context.Context, token, trustDomain string, kind Kind, node string, now func() time.Time,
	send func(ctx context.Context, token string, csr []byte) (*Issued, error),
) (*Credential, error) {
	parsed, err := parseToken(token)
	if err != nil {
		return nil, err
	}
	node = config.CanonicalNodeName(node)
	if !kind.valid() || !nodeName.MatchString(node) || !domainName.MatchString(trustDomain) {
		return nil, fmt.Errorf(badNodeName, node)
	}
	key, csr, err := newRequest(trustDomain, kind, node)
	if err != nil {
		return nil, err
	}
	issued, err := send(ctx, token, csr)
	if err != nil {
		return nil, err
	}
	// JoinTLS compared the fingerprint already. This catches a caller that forgot to use it.
	var certs []*x509.Certificate
	for _, der := range issued.Bundle {
		if ca, err := x509.ParseCertificate(der); err == nil {
			certs = append(certs, ca)
		}
	}
	if len(pinnedCerts(certs, parsed.pins)) == 0 {
		return nil, errors.New("the answer does not come from the master the join token came from")
	}
	return newCredential(trustDomain, kind, node, key, issued, now)
}

func (c *Credential) certificate() *tls.Certificate {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tls
}

// Leaf returns the current certificate.
func (c *Credential) Leaf() *x509.Certificate { return c.certificate().Leaf }

// Verifier checks other nodes against the CAs this node trusts. It does not know who is revoked.
func (c *Credential) Verifier() *Verifier {
	return &Verifier{domain: c.domain, now: c.now, roots: func() []*x509.Certificate {
		c.mu.RLock()
		defer c.mu.RUnlock()
		return c.roots
	}}
}

// Renew gets a new certificate for a new key. send is an RPC over a connection made with ClientTLS.
func (c *Credential) Renew(ctx context.Context, send func(ctx context.Context, csr []byte) (*Issued, error)) error {
	key, csr, err := newRequest(c.domain, c.kind, c.node)
	if err != nil {
		return err
	}
	issued, err := send(ctx, csr)
	if err != nil {
		return err
	}
	return c.install(key, issued)
}

// renewAt is two thirds into the certificate's life, which leaves eight hours for a master that is
// down.
func (c *Credential) renewAt() time.Time {
	leaf := c.Leaf()
	return leaf.NotAfter.Add(-Lifetime / 3)
}

// Run renews the certificate in time until ctx ends. Failures go to onError and are tried again.
func (c *Credential) Run(ctx context.Context, send func(ctx context.Context, csr []byte) (*Issued, error), onError func(error)) {
	const first, longest = time.Second, 5 * time.Minute
	retry := first
	for {
		wait := c.renewAt().Sub(c.now())
		if wait > 0 {
			// Spread out, so that nodes that joined together do not renew together. Short waits also
			// notice a clock that jumped, or a machine that slept.
			wait = min(wait+rand.N(10*time.Minute), 10*time.Minute)
		} else {
			attempt, cancel := context.WithTimeout(ctx, time.Minute)
			err := c.Renew(attempt, send)
			cancel()
			if err == nil {
				// A pause even now: with the clocks far apart, the new certificate is due at once.
				retry, wait = first, time.Minute
			} else {
				if ctx.Err() == nil && onError != nil {
					onError(err)
				}
				wait = retry + rand.N(retry)
				retry = min(2*retry, longest)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
