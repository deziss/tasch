package pki

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

var ctx = context.Background()

type clock struct{ offset atomic.Int64 }

func (c *clock) now() time.Time      { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *clock) add(d time.Duration) { c.offset.Add(int64(d)) }

type cluster struct {
	*Authority
	t     *testing.T
	c     *clock
	store *Memory
	file  FileCAStore
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	k := &cluster{t: t, c: &clock{}, store: NewMemory(), file: FileCAStore(filepath.Join(t.TempDir(), "ca"))}
	k.Authority = k.open()
	return k
}

func (k *cluster) open() *Authority {
	k.t.Helper()
	a, err := OpenAuthority(k.file, k.store, Options{Now: k.c.now})
	if err != nil {
		k.t.Fatal(err)
	}
	return a
}

func (k *cluster) token(kind Kind, node string) string {
	k.t.Helper()
	raw, _, err := k.CreateJoinToken(ctx, JoinRequest{Kind: kind, Node: node, CreatedBy: "root"})
	if err != nil {
		k.t.Fatal(err)
	}
	return raw
}

func (k *cluster) join(kind Kind, node string) *Credential {
	k.t.Helper()
	c, err := Join(ctx, k.token(kind, node), "tasch", kind, node, k.c.now, k.Authority.Join)
	if err != nil {
		k.t.Fatal(err)
	}
	return c
}

func (k *cluster) renew(c *Credential) error {
	return c.Renew(ctx, func(ctx context.Context, csr []byte) (*Issued, error) { return k.Renew(ctx, c.Leaf(), csr) })
}

// connect makes a real TLS connection and returns what each side thought of it.
func connect(t *testing.T, server, client *tls.Config) (serverErr, clientErr error, state tls.ConnectionState) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		raw, err := l.Accept()
		if err != nil {
			done <- err
			return
		}
		defer raw.Close()
		conn := tls.Server(raw, server)
		if err = conn.Handshake(); err == nil {
			state = conn.ConnectionState()
			_, err = conn.Write([]byte("x"))
		}
		done <- err
	}()
	conn, clientErr := tls.Dial("tcp", l.Addr().String(), client)
	if clientErr == nil {
		defer conn.Close()
		// In TLS 1.3 a refused client only learns of it when it reads.
		_, clientErr = conn.Read(make([]byte, 1))
	}
	return <-done, clientErr, state
}

func TestJoinOverTLS(t *testing.T) {
	k := newCluster(t)
	master, err := k.Enroll(ctx, KindMaster, "m1", []string{"m1.example"}, []net.IP{net.IPv4(10, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	server := ServerTLS(master, k.Verifier(), true, KindWorker, KindMaster)
	token := k.token(KindWorker, "GPU1") // as a Windows host spells it
	first, err := JoinTLS(token, "tasch", k.c.now)
	if err != nil {
		t.Fatal(err)
	}
	if s, c, state := connect(t, server, first); s != nil || c != nil || len(state.PeerCertificates) != 0 || state.Version != tls.VersionTLS13 {
		t.Fatalf("joining connection: %v, %v", s, c)
	}
	worker, err := Join(ctx, token, "tasch", KindWorker, "GPU1", k.c.now, k.Authority.Join)
	if err != nil {
		t.Fatal(err)
	}
	s, c, state := connect(t, server, ClientTLS(worker, worker.Verifier()))
	if s != nil || c != nil {
		t.Fatalf("worker's connection: %v, %v", s, c)
	}
	peer, err := k.Verifier().VerifyState(ctx, &state, KindWorker)
	if err != nil || peer.Node != "gpu1" || peer.Kind != KindWorker {
		t.Errorf("peer = %+v, %v", peer, err)
	}
	leaf := worker.Leaf()
	if got := leaf.URIs[0].String(); got != "spiffe://tasch/worker/gpu1" {
		t.Errorf("SPIFFE ID = %s", got)
	}
	if life := leaf.NotAfter.Sub(k.c.now()); life > Lifetime || life < Lifetime-time.Minute {
		t.Errorf("lifetime = %v", life)
	}
	if leaf.IsCA || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || len(leaf.DNSNames) != 0 {
		t.Errorf("a worker's certificate allows too much: %+v", leaf)
	}
	if err := master.Leaf().VerifyHostname("m1.example"); err != nil {
		t.Error(err)
	}
}

func TestJoinTokenWorksOnce(t *testing.T) {
	k := newCluster(t)
	token := k.token(KindWorker, "w1")
	var wg sync.WaitGroup
	var joined, used atomic.Int32
	for range 20 {
		wg.Go(func() {
			_, err := Join(ctx, token, "tasch", KindWorker, "w1", k.c.now, k.Authority.Join)
			switch {
			case err == nil:
				joined.Add(1)
			case errors.Is(err, ErrTokenUsed):
				used.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if joined.Load() != 1 || used.Load() != 19 {
		t.Errorf("one token let %d nodes in and refused %d", joined.Load(), used.Load())
	}
}

func TestBadJoinTokens(t *testing.T) {
	k := newCluster(t)
	token, other := k.token(KindWorker, "w1"), k.token(KindWorker, "w2")
	parts, theirs := strings.Split(token, "_"), strings.Split(other, "_")
	_, csr, _ := newRequest("tasch", KindWorker, "w1")
	for name, bad := range map[string]string{
		"empty": "", "prefix": joinPrefix, "service token": "tasch_x_y",
		"other secret": strings.Join([]string{parts[0], parts[1], theirs[2], parts[3]}, "_"),
		"other ID":     strings.Join([]string{parts[0], theirs[1], parts[2], parts[3]}, "_"),
		"unknown ID":   strings.Join([]string{parts[0], "00", parts[2], parts[3]}, "_"),
		"no secret":    strings.Join([]string{parts[0], parts[1], "", parts[3]}, "_"),
		"no pin":       strings.Join([]string{parts[0], parts[1], parts[2], ""}, "_"),
	} {
		if _, err := k.Authority.Join(ctx, bad, csr); !errors.Is(err, ErrBadToken) {
			t.Errorf("%s: %v", name, err)
		}
	}
	rec, _ := k.store.Token(ctx, parts[1])
	if strings.Contains(fmt.Sprintf("%+v %s", rec, rec.Hash[:]), parts[2]) {
		t.Error("the store holds the token itself")
	}
	k.c.add(defaultJoinTTL)
	if _, err := k.Authority.Join(ctx, token, csr); !errors.Is(err, ErrTokenExpired) {
		t.Errorf("expired: %v", err)
	}
}

func TestCreateJoinTokenRefuses(t *testing.T) {
	k := newCluster(t)
	for name, r := range map[string]JoinRequest{
		"no kind":             {Node: "w1"},
		"unknown kind":        {Kind: "admin", Node: "w1"},
		"no name":             {Kind: KindWorker},
		"path in the name":    {Kind: KindWorker, Node: "../master/m1"},
		"space in the name":   {Kind: KindWorker, Node: "a b"},
		"a week":              {Kind: KindWorker, Node: "w1", TTL: 7 * 24 * time.Hour},
		"negative":            {Kind: KindWorker, Node: "w1", TTL: -1},
		"worker with address": {Kind: KindWorker, Node: "w1", DNSNames: []string{"m1"}},
	} {
		if _, _, err := k.CreateJoinToken(ctx, r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRequestsForMoreAreRefused(t *testing.T) {
	k := newCluster(t)
	token := k.token(KindWorker, "w1")
	key, _ := newKey()
	id := func(kind Kind, node string) []*url.URL { return []*url.URL{spiffeID("tasch", kind, node)} }
	good := func() *x509.CertificateRequest {
		return &x509.CertificateRequest{Subject: pkix.Name{CommonName: "w1"}, URIs: id(KindWorker, "w1")}
	}
	make := func(change func(*x509.CertificateRequest), signer crypto.Signer) []byte {
		r := good()
		change(r)
		der, err := x509.CreateCertificateRequest(rand.Reader, r, signer)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	ext := func(oid []int, v any) func(*x509.CertificateRequest) {
		b, _ := asn1.Marshal(v)
		return func(r *x509.CertificateRequest) { r.ExtraExtensions = []pkix.Extension{{Id: oid, Value: b}} }
	}
	keep := func(*x509.CertificateRequest) {}
	weak, _ := rsa.GenerateKey(rand.Reader, 2048)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	unsigned := make(keep, key)
	unsigned[len(unsigned)-1] ^= 1

	requests := map[string][]byte{
		"another node":       make(func(r *x509.CertificateRequest) { r.URIs = id(KindWorker, "w2") }, key),
		"a master":           make(func(r *x509.CertificateRequest) { r.URIs = id(KindMaster, "w1") }, key),
		"two names":          make(func(r *x509.CertificateRequest) { r.URIs = append(r.URIs, id(KindMaster, "m1")...) }, key),
		"no name":            make(func(r *x509.CertificateRequest) { r.URIs = nil }, key),
		"other cluster":      make(func(r *x509.CertificateRequest) { r.URIs[0].Host = "other" }, key),
		"another subject":    make(func(r *x509.CertificateRequest) { r.Subject.CommonName = "m1" }, key),
		"chosen generation":  make(func(r *x509.CertificateRequest) { r.Subject.SerialNumber = "99" }, key),
		"a host name":        make(func(r *x509.CertificateRequest) { r.DNSNames = []string{"m1.example"} }, key),
		"an address":         make(func(r *x509.CertificateRequest) { r.IPAddresses = []net.IP{net.IPv4(10, 0, 0, 1)} }, key),
		"an email":           make(func(r *x509.CertificateRequest) { r.EmailAddresses = []string{"a@b"} }, key),
		"server usage":       make(ext([]int{2, 5, 29, 37}, []asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 1}}), key),
		"to be a CA":         make(ext([]int{2, 5, 29, 19}, struct{ CA bool }{true}), key),
		"to sign":            make(ext([]int{2, 5, 29, 15}, asn1.BitString{Bytes: []byte{4}, BitLength: 6}), key),
		"an RSA key":         make(keep, weak),
		"another curve":      make(keep, p384),
		"a broken signature": unsigned,
		"garbage":            []byte("garbage"),
		"huge":               bytes.Repeat([]byte{0x30}, 1<<20),
	}
	for name, csr := range requests {
		if _, err := k.Authority.Join(ctx, token, csr); !errors.Is(err, ErrBadRequest) {
			t.Errorf("joining as %s: %v", name, err)
		}
	}
	// None of them used the token up. Renewing goes through the same check.
	w1, err := Join(ctx, token, "tasch", KindWorker, "w1", k.c.now, k.Authority.Join)
	if err != nil {
		t.Fatal(err)
	}
	for name, csr := range requests {
		if _, err := k.Renew(ctx, w1.Leaf(), csr); !errors.Is(err, ErrBadRequest) {
			t.Errorf("renewing as %s: %v", name, err)
		}
	}
}

func TestWorkerIsNotAMaster(t *testing.T) {
	k := newCluster(t)
	master, worker := k.join(KindMaster, "m1"), k.join(KindWorker, "w1")
	other := k.join(KindWorker, "w2")

	// As a client where a master is required, such as the Raft port.
	s, c, _ := connect(t, ServerTLS(master, k.Verifier(), false, KindMaster), ClientTLS(worker, worker.Verifier()))
	if !errors.Is(s, ErrBadCert) || c == nil {
		t.Errorf("a worker connected to a port for masters: %v, %v", s, c)
	}
	// As a server that other workers take for the master.
	if _, c, _ = connect(t, ServerTLS(worker, k.Verifier(), true, KindWorker), ClientTLS(other, other.Verifier())); !errors.Is(c, ErrBadCert) {
		t.Errorf("a worker passed for a master: %v", c)
	}
	// As a server that a joining node would send its token to.
	join, _ := JoinTLS(k.token(KindWorker, "w3"), "tasch", k.c.now)
	if _, c, _ = connect(t, ServerTLS(worker, k.Verifier(), true, KindWorker), join); !errors.Is(c, ErrBadCert) {
		t.Errorf("a worker received a join token: %v", c)
	}
	// Even a certificate with the right usage is judged by its kind.
	_, err := k.Verifier().verify(ctx, worker.Leaf(), x509.ExtKeyUsageClientAuth, []Kind{KindMaster})
	if !errors.Is(err, ErrBadCert) || !strings.Contains(err.Error(), "required") {
		t.Errorf("kind: %v", err)
	}
	_, err = k.Verifier().verify(ctx, worker.Leaf(), x509.ExtKeyUsageServerAuth, []Kind{KindWorker})
	if !errors.Is(err, ErrBadCert) {
		t.Errorf("usage: %v", err)
	}
	if s, c, _ = connect(t, ServerTLS(master, k.Verifier(), false, KindMaster), ClientTLS(master, master.Verifier())); s != nil || c != nil {
		t.Errorf("a master was refused: %v, %v", s, c)
	}
}

func TestImpostors(t *testing.T) {
	k, evil := newCluster(t), newCluster(t) // the same trust domain, another CA
	master, worker := k.join(KindMaster, "m1"), k.join(KindWorker, "w1")
	evilMaster, evilWorker := evil.join(KindMaster, "m1"), evil.join(KindWorker, "w1")

	if s, _, _ := connect(t, ServerTLS(master, k.Verifier(), true, KindWorker), ClientTLS(evilWorker, k.Verifier())); !errors.Is(s, ErrBadCert) {
		t.Errorf("a worker of another CA: %v", s)
	}
	if _, c, _ := connect(t, ServerTLS(evilMaster, evil.Verifier(), true, KindWorker), ClientTLS(worker, worker.Verifier())); !errors.Is(c, ErrBadCert) {
		t.Errorf("a master of another CA: %v", c)
	}
	token := k.token(KindWorker, "w2")
	join, _ := JoinTLS(token, "tasch", k.c.now)
	if _, c, _ := connect(t, ServerTLS(evilMaster, evil.Verifier(), true, KindWorker), join); c == nil || !strings.Contains(c.Error(), "fingerprint") {
		t.Errorf("a token was sent to a master with another CA: %v", c)
	}
	// Showing the real, public CA certificate next to one's own does not help.
	showy := &Credential{tls: &tls.Certificate{
		Certificate: [][]byte{evilMaster.Leaf().Raw, k.Bundle()[0].Raw}, PrivateKey: evilMaster.tls.PrivateKey, Leaf: evilMaster.Leaf(),
	}}
	if _, c, _ := connect(t, ServerTLS(showy, evil.Verifier(), true, KindWorker), join); !errors.Is(c, ErrBadCert) {
		t.Errorf("a master that shows the real CA: %v", c)
	}
	// Nor does a stolen certificate without its key.
	wrong, _ := newKey()
	noKey := &Credential{tls: &tls.Certificate{Certificate: worker.tls.Certificate, PrivateKey: wrong, Leaf: worker.Leaf()}}
	if s, _, _ := connect(t, ServerTLS(master, k.Verifier(), true, KindWorker), ClientTLS(noKey, k.Verifier())); s == nil {
		t.Error("a certificate was accepted without its key")
	}
	if s, _, _ := connect(t, ServerTLS(master, k.Verifier(), false, KindWorker), &tls.Config{InsecureSkipVerify: true}); !errors.Is(s, ErrBadCert) {
		t.Errorf("no certificate where one is required: %v", s)
	}
	old := ClientTLS(worker, worker.Verifier())
	old.MinVersion, old.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	if s, _, _ := connect(t, ServerTLS(master, k.Verifier(), true, KindWorker), old); s == nil {
		t.Error("TLS 1.2 was accepted")
	}
	// An answer that does not come from the pinned CA, for a caller that forgot JoinTLS.
	if _, err := Join(ctx, token, "tasch", KindWorker, "w2", k.c.now, func(context.Context, string, []byte) (*Issued, error) {
		_, csr, _ := newRequest("tasch", KindWorker, "w2")
		return evil.Authority.Join(ctx, evil.token(KindWorker, "w2"), csr)
	}); err == nil {
		t.Error("an answer from another CA was accepted")
	}
}

func TestOddCertificatesFromTheRealCA(t *testing.T) {
	k := newCluster(t)
	k.join(KindWorker, "w1")
	s := k.current()
	key, _ := newKey()
	for name, change := range map[string]func(*x509.Certificate){
		"no name":        func(c *x509.Certificate) { c.URIs = nil },
		"two names":      func(c *x509.Certificate) { c.URIs = append(c.URIs, spiffeID("tasch", KindMaster, "m1")) },
		"longer path":    func(c *x509.Certificate) { c.URIs[0].Path += "/x" },
		"other domain":   func(c *x509.Certificate) { c.URIs[0].Host = "other" },
		"other scheme":   func(c *x509.Certificate) { c.URIs[0].Scheme = "https" },
		"query":          func(c *x509.Certificate) { c.URIs[0].RawQuery = "a=b" },
		"escaped slash":  func(c *x509.Certificate) { c.URIs[0].RawPath, c.URIs[0].Path = "/worker%2fw1", "/worker/w1" },
		"no generation":  func(c *x509.Certificate) { c.Subject.SerialNumber = "" },
		"a CA":           func(c *x509.Certificate) { c.IsCA = true },
		"never recorded": func(c *x509.Certificate) { c.URIs[0].Path = "/worker/w9" },
	} {
		tmpl := &x509.Certificate{
			SerialNumber: serial(), Subject: pkix.Name{CommonName: "w1", SerialNumber: "1"},
			NotBefore: k.c.now().Add(-time.Minute), NotAfter: k.c.now().Add(time.Hour), BasicConstraintsValid: true,
			URIs: []*url.URL{spiffeID("tasch", KindWorker, "w1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}
		change(tmpl)
		der, err := x509.CreateCertificate(rand.Reader, tmpl, s.Active.cert, key.Public(), s.Active.key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			continue // refused even earlier
		}
		if p, err := k.Verifier().Verify(ctx, cert, KindWorker, KindMaster); !errors.Is(err, ErrBadCert) {
			t.Errorf("%s: %+v, %v", name, p, err)
		}
	}
}

func TestRevocation(t *testing.T) {
	k := newCluster(t)
	master, worker := k.join(KindMaster, "m1"), k.join(KindWorker, "w1")
	server := ServerTLS(master, k.Verifier(), true, KindWorker)
	_, _, open := connect(t, server, ClientTLS(worker, worker.Verifier()))
	pending := k.token(KindWorker, "w1")
	if err := k.Revoke(ctx, KindWorker, "W1", "root"); err != nil {
		t.Fatal(err)
	}
	if s, c, _ := connect(t, server, ClientTLS(worker, worker.Verifier())); !errors.Is(s, ErrRevoked) || c == nil {
		t.Errorf("new connection of a revoked node: %v, %v", s, c)
	}
	if _, err := k.Verifier().VerifyState(ctx, &open, KindWorker); !errors.Is(err, ErrRevoked) {
		t.Errorf("open connection of a revoked node: %v", err)
	}
	if err := k.renew(worker); !errors.Is(err, ErrRevoked) {
		t.Errorf("a revoked node renewed: %v", err)
	}
	if _, err := Join(ctx, pending, "tasch", KindWorker, "w1", k.c.now, k.Authority.Join); !errors.Is(err, ErrBadToken) {
		t.Errorf("a token from before the revocation: %v", err)
	}
	// Joining again with a new token works, and does not bring the old certificate back.
	again := k.join(KindWorker, "w1")
	if s, _, _ := connect(t, server, ClientTLS(again, again.Verifier())); s != nil {
		t.Errorf("after joining again: %v", s)
	}
	if s, _, _ := connect(t, server, ClientTLS(worker, worker.Verifier())); !errors.Is(s, ErrRevoked) {
		t.Errorf("the old certificate after joining again: %v", s)
	}
	if err := k.renew(worker); !errors.Is(err, ErrRevoked) {
		t.Errorf("renewing the old certificate after joining again: %v", err)
	}
	// The other node with this name is a different one.
	k.join(KindMaster, "w1")
	if err := k.Revoke(ctx, KindMaster, "w1", "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Verifier().Verify(ctx, again.Leaf(), KindWorker); err != nil {
		t.Errorf("revoking a master revoked the worker with the same name: %v", err)
	}
	if err := k.Revoke(ctx, KindWorker, "nobody", "root"); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoking an unknown node: %v", err)
	}
	// A revoked master is refused by other masters, which can ask.
	m2 := k.join(KindMaster, "m2")
	_ = k.Revoke(ctx, KindMaster, "m1", "root")
	if _, c, _ := connect(t, server, ClientTLS(m2, k.Verifier())); !errors.Is(c, ErrRevoked) {
		t.Errorf("a master connected to a revoked one: %v", c)
	}
}

type brokenStore struct {
	*Memory
	err error
}

func (b brokenStore) Node(context.Context, Kind, string) (Node, error) { return Node{}, b.err }

func TestStoreFailureRefuses(t *testing.T) {
	k := newCluster(t)
	worker := k.join(KindWorker, "w1")
	k.Authority.store = brokenStore{k.store, errors.New("no leader")}
	if _, err := k.Verifier().Verify(ctx, worker.Leaf(), KindWorker); err == nil {
		t.Error("a node was accepted although its revocation could not be checked")
	}
}

func TestRenewalAndExpiry(t *testing.T) {
	k := newCluster(t)
	worker := k.join(KindWorker, "w1")
	old := worker.Leaf()
	k.c.add(20 * time.Hour)
	if err := k.renew(worker); err != nil {
		t.Fatal(err)
	}
	if old.PublicKey.(*ecdsa.PublicKey).Equal(worker.Leaf().PublicKey) || !worker.Leaf().NotAfter.After(old.NotAfter) {
		t.Error("the certificate was not replaced with one for a new key")
	}
	k.c.add(Lifetime - 20*time.Hour + time.Second)
	_, csr, _ := newRequest("tasch", KindWorker, "w1")
	if _, err := k.Renew(ctx, old, csr); !errors.Is(err, ErrBadCert) {
		t.Errorf("an expired certificate was renewed: %v", err)
	}
	if _, err := k.Verifier().Verify(ctx, worker.Leaf(), KindWorker); err != nil {
		t.Errorf("the renewed certificate: %v", err)
	}
	// A worker may not renew into another node's name.
	_, csr, _ = newRequest("tasch", KindWorker, "w2")
	if _, err := k.Renew(ctx, worker.Leaf(), csr); !errors.Is(err, ErrBadRequest) {
		t.Errorf("renewing as another node: %v", err)
	}
}

func TestRenewRefusesAWrongAnswer(t *testing.T) {
	k := newCluster(t)
	w1 := k.join(KindWorker, "w1")
	before := w1.Leaf()
	for name, send := range map[string]func(context.Context, []byte) (*Issued, error){
		"for another key": func(ctx context.Context, _ []byte) (*Issued, error) {
			_, csr, _ := newRequest("tasch", KindWorker, "w1")
			return k.Renew(ctx, before, csr)
		},
		"from no known CA": func(ctx context.Context, csr []byte) (*Issued, error) {
			i, err := k.Renew(ctx, before, csr)
			i.Bundle = nil
			return i, err
		},
		"for another node": func(ctx context.Context, csr []byte) (*Issued, error) {
			r, _ := x509.ParseCertificateRequest(csr)
			return k.issue(Node{Kind: KindWorker, Name: "w2"}, r.PublicKey.(*ecdsa.PublicKey), k.c.now())
		},
	} {
		if err := w1.Renew(ctx, send); err == nil || w1.Leaf() != before {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRotationKeepsEveryNodeConnected(t *testing.T) {
	k := newCluster(t)
	master, worker := k.join(KindMaster, "m1"), k.join(KindWorker, "w1")
	check := func(when string) {
		t.Helper()
		if s, c, _ := connect(t, ServerTLS(master, k.Verifier(), false, KindWorker), ClientTLS(worker, worker.Verifier())); s != nil || c != nil {
			t.Fatalf("%s: %v, %v", when, s, c)
		}
		join, err := JoinTLS(k.token(KindWorker, "new"), "tasch", k.c.now)
		if err != nil {
			t.Fatal(err)
		}
		if _, c, _ := connect(t, ServerTLS(master, k.Verifier(), true, KindWorker), join); c != nil {
			t.Fatalf("%s: a new node cannot join: %v", when, c)
		}
	}
	first := k.Bundle()[0]
	oldLeaf := worker.Leaf()
	if err := k.Rotate(); err != nil {
		t.Fatal(err)
	}
	if err := k.Rotate(); err == nil {
		t.Error("a second rotation started during the first")
	}
	steps := 0
	// The master renews at other hours than the worker, so old and new certificates meet.
	for hour := range 60 {
		if hour%16 == 3 {
			if err := k.renew(worker); err != nil {
				t.Fatal(err)
			}
		}
		if hour%16 == 11 {
			if err := k.renew(master); err != nil {
				t.Fatal(err)
			}
		}
		check(fmt.Sprintf("hour %d", hour))
		k.c.add(time.Hour)
		changed, err := k.Advance()
		if err != nil {
			t.Fatal(err)
		}
		if changed {
			steps++
			if hour < 24*steps {
				t.Errorf("step %d came after only %d hours", steps, hour+1)
			}
		}
	}
	if steps != 2 || len(k.Bundle()) != 1 || k.Bundle()[0].Equal(first) {
		t.Errorf("after %d steps the bundle has %d CAs", steps, len(k.Bundle()))
	}
	// What the old CA signed is worthless now, even to somebody who turns the clock back.
	late := k.Verifier()
	late.now = func() time.Time { return oldLeaf.NotBefore.Add(time.Hour) }
	if _, err := late.Verify(ctx, oldLeaf, KindWorker); !errors.Is(err, ErrBadCert) {
		t.Errorf("a certificate from the dropped CA: %v", err)
	}
	if a := k.open(); !a.Bundle()[0].Equal(k.Bundle()[0]) {
		t.Error("the rotation did not reach the disk")
	}
}

func TestOldCAIsReplacedInTime(t *testing.T) {
	k := newCluster(t)
	if changed, err := k.Advance(); changed || err != nil {
		t.Errorf("a new CA is being replaced: %v", err)
	}
	k.c.add(caLifetime - rotateBefore + time.Hour)
	if changed, err := k.Advance(); !changed || err != nil || len(k.Bundle()) != 2 {
		t.Errorf("an old CA is not being replaced: %v", err)
	}
}

func TestCAFile(t *testing.T) {
	k := newCluster(t)
	worker := k.join(KindWorker, "w1")
	path := string(k.file)
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v, %v", info.Mode(), err)
		}
	}
	// A restart keeps the CA.
	if _, err := k.open().Verifier().Verify(ctx, worker.Leaf(), KindWorker); err != nil {
		t.Errorf("after a restart: %v", err)
	}
	if _, err := OpenAuthority(k.file, k.store, Options{TrustDomain: "other"}); err == nil {
		t.Error("the trust domain changed under existing certificates")
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, 0o644)
		if _, err := OpenAuthority(k.file, k.store, Options{}); err == nil {
			t.Error("a CA key everyone can read was used")
		}
		_ = os.Chmod(path, 0o600)
	}
	// A damaged file must stop the start, not produce a new CA.
	_ = os.WriteFile(path, []byte("plain1:{}"), 0o600)
	if _, err := OpenAuthority(k.file, k.store, Options{}); err == nil {
		t.Error("a damaged state was accepted")
	}
	if data, _ := os.ReadFile(path); string(data) != "plain1:{}" {
		t.Error("a damaged state was overwritten")
	}
}

func TestCredentialFile(t *testing.T) {
	k := newCluster(t)
	worker := k.join(KindWorker, "w1")
	path := filepath.Join(t.TempDir(), "node")
	if _, err := LoadCredential(path, k.c.now); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("never joined: %v", err)
	}
	if err := worker.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	if err := k.renew(worker); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadCredential(path, k.c.now)
	if err != nil || !loaded.Leaf().Equal(worker.Leaf()) {
		t.Errorf("the renewed certificate was not stored: %v", err)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v", info.Mode())
		}
	}
	k.c.add(Lifetime + time.Minute)
	if _, err := LoadCredential(path, k.c.now); !errors.Is(err, ErrBadCert) {
		t.Errorf("expired while the node was off: %v", err)
	}
}

func TestRunRenewsInTimeAndSurvivesAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newCluster(t)
		worker := k.join(KindWorker, "w1")
		start := time.Now()
		run, stop := context.WithCancel(ctx)
		var renewals, failures int
		var at []time.Duration
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.Run(run, func(ctx context.Context, csr []byte) (*Issued, error) {
				since := time.Since(start)
				if since > 30*time.Hour && since < 37*time.Hour {
					return nil, errors.New("the master is down")
				}
				renewals++
				at = append(at, since)
				return k.Renew(ctx, worker.Leaf(), csr)
			}, func(error) { failures++ })
		}()
		for range 72 {
			time.Sleep(time.Hour)
			if !worker.Leaf().NotAfter.After(time.Now()) {
				t.Fatalf("expired after %v", time.Since(start))
			}
		}
		stop()
		<-done
		if renewals != 4 || at[0] < 16*time.Hour || at[0] > 16*time.Hour+20*time.Minute {
			t.Errorf("renewed at %v, want about every 16 hours", at)
		}
		if failures < 10 || failures > 120 {
			t.Errorf("%d attempts during five hours of outage", failures)
		}
	})
}
