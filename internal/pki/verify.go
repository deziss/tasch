package pki

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

// Peer is the node a verified certificate belongs to.
type Peer struct {
	Kind       Kind
	Node       string
	Generation uint64
	Expires    time.Time
}

// Verifier checks node certificates.
type Verifier struct {
	domain string
	roots  func() []*x509.Certificate
	now    func() time.Time
	// member asks whether the node is still part of the cluster. Workers have no way to ask, so for
	// them a revoked master stays trusted until its certificate expires.
	member func(context.Context, *Peer) error
}

// Verify checks a certificate used as a TLS client and that its kind is one of kinds.
func (v *Verifier) Verify(ctx context.Context, cert *x509.Certificate, kinds ...Kind) (*Peer, error) {
	return v.verify(ctx, cert, x509.ExtKeyUsageClientAuth, kinds)
}

// VerifyState returns the caller of a request from its connection, or nil without an error if it
// presented no certificate. Call it for every request: it notices revocation and expiry after the
// handshake.
func (v *Verifier) VerifyState(ctx context.Context, state *tls.ConnectionState, kinds ...Kind) (*Peer, error) {
	if state == nil || len(state.PeerCertificates) == 0 {
		return nil, nil
	}
	return v.Verify(ctx, state.PeerCertificates[0], kinds...)
}

func (v *Verifier) verify(ctx context.Context, cert *x509.Certificate, usage x509.ExtKeyUsage, kinds []Kind) (*Peer, error) {
	refuse := func(format string, args ...any) (*Peer, error) {
		return nil, fmt.Errorf("%w: %s", ErrBadCert, fmt.Sprintf(format, args...))
	}
	if cert == nil {
		return refuse("none presented")
	}
	pool := x509.NewCertPool()
	for _, c := range v.roots() {
		pool.AddCert(c)
	}
	// Intermediates are left out on purpose: the authority never issues any.
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots: pool, CurrentTime: v.now(), KeyUsages: []x509.ExtKeyUsage{usage},
	}); err != nil {
		return refuse("%v", err)
	}
	if cert.IsCA || len(cert.URIs) != 1 {
		return refuse("it does not belong to a node")
	}
	kind, node, err := parseID(cert.URIs[0], v.domain)
	if err != nil {
		return refuse("%v", err)
	}
	if !slices.Contains(kinds, kind) {
		return refuse("%s is a %s, and %v is required", node, kind, kinds)
	}
	generation, err := strconv.ParseUint(cert.Subject.SerialNumber, 10, 64)
	if err != nil {
		return refuse("it has no generation")
	}
	p := &Peer{Kind: kind, Node: node, Generation: generation, Expires: cert.NotAfter}
	if v.member != nil {
		if err := v.member(ctx, p); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// ServerTLS returns settings for a server that presents cred and accepts clients of the given kinds.
// With optional set, clients without a certificate get in too and must be identified another way;
// one that presents a certificate must still have a good one.
func ServerTLS(cred *Credential, v *Verifier, optional bool, kinds ...Kind) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return cred.certificate(), nil
		},
		// The check is done below rather than by crypto/tls, whose list of CAs cannot change while
		// the server runs. crypto/tls still makes the client prove that it holds the key.
		ClientAuth: tls.RequestClientCert,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				if optional {
					return nil
				}
				return fmt.Errorf("%w: none presented", ErrBadCert)
			}
			_, err := v.Verify(context.Background(), state.PeerCertificates[0], kinds...)
			return err
		},
	}
}

// ClientTLS returns settings for connecting to a master. It is recognised by its certificate's kind,
// not by its address, so masters can move. A worker's certificate is refused even if the worker sits
// at the master's address. With several masters pass the authority's Verifier, which knows about
// revoked ones; a worker passes cred.Verifier().
func ClientTLS(cred *Credential, v *Verifier) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return cred.certificate(), nil
		},
		// Turns off only the check of address and public CAs. VerifyConnection replaces it and runs
		// for every connection, resumed ones included.
		InsecureSkipVerify: true, //nolint:gosec // see above
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return fmt.Errorf("%w: none presented", ErrBadCert)
			}
			_, err := v.verify(context.Background(), state.PeerCertificates[0], x509.ExtKeyUsageServerAuth, []Kind{KindMaster})
			return err
		},
	}
}

// JoinTLS returns settings for the one connection on which a node sends its join token. The node
// trusts nobody yet, so the master has to present a CA whose fingerprint is in the token, and a
// master's certificate from it.
func JoinTLS(token, trustDomain string, now func() time.Time) (*tls.Config, error) {
	parsed, err := parseToken(token)
	if err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection checks against the fingerprint
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return fmt.Errorf("%w: none presented", ErrBadCert)
			}
			pinned := pinnedCerts(state.PeerCertificates, parsed.pins)
			if len(pinned) == 0 {
				return errors.New("this is not the master the join token came from: its certificate authority has another fingerprint")
			}
			v := &Verifier{domain: trustDomain, now: now, roots: func() []*x509.Certificate { return pinned }}
			_, err := v.verify(context.Background(), state.PeerCertificates[0], x509.ExtKeyUsageServerAuth, []Kind{KindMaster})
			return err
		},
	}, nil
}

func pinnedCerts(certs []*x509.Certificate, pins []string) []*x509.Certificate {
	var out []*x509.Certificate
	for _, c := range certs {
		if slices.Contains(pins, Fingerprint(c)) {
			out = append(out, c)
		}
	}
	return out
}
