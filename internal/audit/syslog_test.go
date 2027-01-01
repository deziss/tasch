package audit

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"net"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// server collects octet-counted messages from every connection.
func server(t *testing.T, ln net.Listener) (<-chan string, <-chan net.Conn) {
	msgs, conns := make(chan string, 1000), make(chan net.Conn, 100)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns <- c
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					n, err := r.ReadString(' ')
					if err != nil {
						return
					}
					size, err := strconv.Atoi(strings.TrimSuffix(n, " "))
					if err != nil {
						t.Errorf("framing: %q", n)
						return
					}
					b := make([]byte, size)
					if _, err := io.ReadFull(r, b); err != nil {
						return
					}
					msgs <- string(b)
				}
			}()
		}
	}()
	return msgs, conns
}

func listen(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func next[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("nothing arrived")
		panic("unreachable")
	}
}

func newSyslog(t *testing.T, cfg SyslogConfig) *Syslog {
	t.Helper()
	s, err := NewSyslog(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_ = s.Close(c)
	})
	return s
}

func message(result string, seq uint64) Message {
	return Message{Entry: Entry{Seq: seq, Time: fixed(), Event: Event{Result: result}}, Line: []byte(`{"seq":` + strconv.FormatUint(seq, 10) + `}`)}
}

func TestSyslogFormat(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	msgs, _ := server(t, ln)
	s := newSyslog(t, SyslogConfig{Network: "tcp", Address: ln.Addr().String(), Hostname: "m1 bad\nname"})
	s.Send(message(ResultOK, 1))
	s.Send(message(ResultDenied, 2))
	anchor := message("", 2)
	anchor.Anchor = true
	s.Send(anchor)
	// Facility 13 (log audit); severity info, or warning for refusals and failures.
	for _, want := range []string{
		`^<110>1 2027-01-02T03:04:05\.123456Z m1_bad_name tasch \d+ audit - \{"seq":1\}$`,
		`^<108>1 .* audit - \{"seq":2\}$`,
		`^<110>1 .* anchor - \{"seq":2\}$`,
	} {
		if got := next(t, msgs); !regexp.MustCompile(want).MatchString(got) {
			t.Errorf("got %q, want %s", got, want)
		}
	}
}

func certificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func TestSyslogTLS(t *testing.T) {
	cert, pool := certificate(t)
	ln := tls.NewListener(listen(t, "127.0.0.1:0"), &tls.Config{Certificates: []tls.Certificate{cert}})
	msgs, _ := server(t, ln)
	s := newSyslog(t, SyslogConfig{Network: "tls", Address: ln.Addr().String(), TLS: &tls.Config{RootCAs: pool}})
	s.Send(message(ResultOK, 1))
	if got := next(t, msgs); !strings.HasSuffix(got, `{"seq":1}`) {
		t.Fatal(got)
	}

	// An unknown certificate is not accepted.
	bad := newSyslog(t, SyslogConfig{Network: "tls", Address: ln.Addr().String()})
	bad.Send(message(ResultOK, 2))
	c, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := bad.Close(c); err == nil || bad.Stats().Sent != 0 || bad.Stats().Dropped != 1 {
		t.Fatalf("%v %+v", err, bad.Stats())
	}
}

func TestSyslogReconnects(t *testing.T) {
	ln := listen(t, "127.0.0.1:0")
	addr := ln.Addr().String()
	msgs, conns := server(t, ln)
	s := newSyslog(t, SyslogConfig{Network: "tcp", Address: addr, RetryBackoff: 5 * time.Millisecond})
	s.Send(message(ResultOK, 1))
	next(t, msgs)
	// The server goes away, and comes back later.
	ln.Close()
	next(t, conns).Close()
	time.Sleep(50 * time.Millisecond) // let the sink see the close; there is no acknowledgement
	s.Send(message(ResultOK, 2))
	time.Sleep(20 * time.Millisecond)
	msgs, _ = server(t, listen(t, addr))
	if got := next(t, msgs); !strings.HasSuffix(got, `{"seq":2}`) {
		t.Fatal(got)
	}
}

// A server that accepts and never reads must not slow Record or cost the file anything.
func TestSyslogStalledServerDoesNotBlockTheFile(t *testing.T) {
	ln := listen(t, "127.0.0.1:0") // never accepted from: the kernel buffers fill and writes stall
	defer ln.Close()
	s := newSyslog(t, SyslogConfig{Network: "tcp", Address: ln.Addr().String(), QueueSize: 4, Timeout: time.Minute})
	path := logPath(t)
	l := open(t, Options{Path: path, Sinks: []Sink{s}})
	e := ev(0)
	for range 1000 {
		e.Targets = append(e.Targets, Target{"job", strings.Repeat("j", 200)})
	}
	start := time.Now()
	for range 60 { // about 14 MB, far beyond any socket buffer
		if err := l.Record(ctx, Required, e); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("took %v", took)
	}
	if rep := verify(t, path, l.Head()); rep.Records != 60 || s.Stats().Dropped == 0 {
		t.Fatalf("%+v %+v", rep, s.Stats())
	}
	// Close gives up with its context rather than waiting out the write.
	c, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	if err := l.Close(c); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("close: %v after %v", err, time.Since(start))
	}
	if st := s.Stats(); st.Sent+st.Dropped != 60 {
		t.Fatalf("%+v", st)
	}
}

func TestSyslogConfigErrors(t *testing.T) {
	for _, cfg := range []SyslogConfig{{Network: "udp", Address: "a:1"}, {Network: "tcp"}} {
		if _, err := NewSyslog(cfg); err == nil {
			t.Errorf("%+v accepted", cfg)
		}
	}
}
