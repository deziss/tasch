// Package pki gives nodes their certificates: a certificate authority inside the master, join tokens
// for new nodes, 24-hour certificates that renew themselves, and the TLS settings that check them.
//
// How a node joins: an admin creates a token for one node name. The token carries the fingerprint of
// the CA, so the node can tell the real master from an impostor before it sends the token. The master
// answers with a certificate for that name. From then on the node renews over connections that use
// the certificate. Every certificate names a kind, master or worker, in a SPIFFE ID
// (spiffe://<trust domain>/worker/<node>), so SPIRE could replace this authority.
//
// Wiring, master: OpenAuthority at start, with a CAStore every master shares and a Store in the
// replicated state; call Advance every few minutes. Serve gRPC with ServerTLS, which must let people
// and joining nodes in without a certificate. An interceptor turns the certificate into a Peer with
// Verifier.VerifyState on every request, which is how revocation reaches open connections; requests
// that name a node must name Peer.Node. Limit connection age to an hour, so that connections do not
// outlive their certificate. Raft uses ServerTLS and ClientTLS with KindMaster required.
//
// Wiring, worker: with no credential on disk, call Join with an RPC made over JoinTLS. Then connect
// with ClientTLS and leave Credential.Run going.
//
// Wiring, the master's own certificate: Authority.Enroll at first start, then Credential.Run with a
// function that calls Authority.Renew directly.
package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Kind separates masters from workers.
type Kind string

const (
	KindMaster Kind = "master"
	KindWorker Kind = "worker"
)

func (k Kind) valid() bool { return k == KindMaster || k == KindWorker }

const (
	// Lifetime is how long a node's certificate lasts. A node that is off for longer needs a new
	// join token.
	Lifetime = 24 * time.Hour
	// backdate tolerates a node whose clock is behind.
	backdate = 5 * time.Minute

	caLifetime = 10 * 365 * 24 * time.Hour
)

var (
	// ErrBadToken covers every join token that was never issued. It does not say what was wrong.
	ErrBadToken = errors.New("invalid join token")
	// ErrTokenUsed and ErrTokenExpired are returned only to a caller who holds the real token.
	ErrTokenUsed    = errors.New("the join token has already been used; create a new one, and if you did not use it yourself, revoke the node")
	ErrTokenExpired = errors.New("the join token has expired; create a new one")
	// ErrBadRequest means a certificate request asks for something the caller is not entitled to.
	ErrBadRequest = errors.New("certificate request refused")
	// ErrBadCert means a certificate does not prove what is needed here.
	ErrBadCert = errors.New("certificate refused")
	// ErrRevoked means the node was revoked, or joined again and this is its old certificate.
	ErrRevoked = errors.New("the node's certificate has been revoked")
	// ErrNotFound is what a Store returns for something it does not hold.
	ErrNotFound = errors.New("not found")
)

var (
	nodeName    = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,251}[a-z0-9])?$`)
	domainName  = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,126}[a-z0-9])?$`)
	badNodeName = "node name %q must be lower case letters, digits, dots, dashes and underscores"
)

func spiffeID(domain string, kind Kind, node string) *url.URL {
	return &url.URL{Scheme: "spiffe", Host: domain, Path: "/" + string(kind) + "/" + node}
}

// parseID accepts exactly what spiffeID produces.
func parseID(u *url.URL, domain string) (Kind, string, error) {
	parts := strings.Split(u.Path, "/")
	if len(parts) == 3 {
		kind, node := Kind(parts[1]), parts[2]
		if kind.valid() && nodeName.MatchString(node) && u.String() == spiffeID(domain, kind, node).String() {
			return kind, node, nil
		}
	}
	return "", "", fmt.Errorf("%q is not a node of %s", u, domain)
}

// Fingerprint identifies a CA certificate.
func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

func newKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

func serial() *big.Int {
	var b [16]byte
	rand.Read(b[:])         //nolint:errcheck // never fails; it ends the process instead
	b[0] = b[0]&0x7f | 0x40 // positive and always the same length
	return new(big.Int).SetBytes(b[:])
}

func newCA(domain string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	n := serial()
	tmpl := &x509.Certificate{
		SerialNumber: n,
		// Distinct names keep verification from confusing an old CA with its successor.
		Subject:   pkix.Name{CommonName: "Tasch CA " + domain + " " + n.Text(16)[:8]},
		NotBefore: now.Add(-backdate), NotAfter: now.Add(caLifetime),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}

// signNode makes a node's certificate. Everything in it comes from the master's records; only the
// public key comes from the node.
func signNode(ca *x509.Certificate, key crypto.Signer, domain string, n Node, pub *ecdsa.PublicKey, now time.Time) ([]byte, error) {
	usages := []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		// The generation lets a certificate from before a revocation be told from one after it,
		// without comparing the clocks of different masters.
		Subject:   pkix.Name{CommonName: n.Name, SerialNumber: strconv.FormatUint(n.Generation, 10)},
		NotBefore: now.Add(-backdate), NotAfter: now.Add(Lifetime),
		URIs:                  []*url.URL{spiffeID(domain, n.Kind, n.Name)},
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if n.Kind == KindMaster {
		// Only masters accept connections, so a worker's certificate cannot even be used as a server.
		usages = append(usages, x509.ExtKeyUsageServerAuth)
		tmpl.DNSNames, tmpl.IPAddresses = n.DNSNames, n.IPs
	}
	tmpl.ExtKeyUsage = usages
	if tmpl.NotAfter.After(ca.NotAfter) {
		return nil, errors.New("the certificate authority expires within a day; rotate it")
	}
	return x509.CreateCertificate(rand.Reader, tmpl, ca, pub, key)
}

// newRequest makes a key and a request that names the node.
func newRequest(domain string, kind Kind, node string) (*ecdsa.PrivateKey, []byte, error) {
	key, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: node}, URIs: []*url.URL{spiffeID(domain, kind, node)},
	}, key)
	return key, csr, err
}

var oidSAN = []int{2, 5, 29, 17}

// checkRequest returns the public key of a request for exactly this node. A request for more is
// refused rather than trimmed: no honest node sends one, so somebody should find out.
func checkRequest(der []byte, domain string, kind Kind, node string) (*ecdsa.PublicKey, error) {
	refuse := func(format string, args ...any) (*ecdsa.PublicKey, error) {
		return nil, fmt.Errorf("%w: %s", ErrBadRequest, fmt.Sprintf(format, args...))
	}
	if len(der) > 16<<10 {
		return refuse("too large")
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return refuse("%v", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return refuse("the sender does not hold the key: %v", err)
	}
	if csr.Subject.String() != (pkix.Name{CommonName: node}).String() {
		return refuse("it is for %q, not %q", csr.Subject, node)
	}
	if len(csr.URIs) != 1 || csr.URIs[0].String() != spiffeID(domain, kind, node).String() {
		return refuse("it is for %v, not %s", csr.URIs, spiffeID(domain, kind, node))
	}
	if len(csr.DNSNames)+len(csr.IPAddresses)+len(csr.EmailAddresses) > 0 {
		return refuse("it asks for more names")
	}
	for _, e := range csr.Extensions {
		if !e.Id.Equal(oidSAN) {
			return refuse("it asks for the extension %v", e.Id)
		}
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return refuse("the key is not ECDSA P-256")
	}
	return pub, nil
}
