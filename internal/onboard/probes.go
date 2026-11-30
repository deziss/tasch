package onboard

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

// Target is what to check: one master endpoint plus how to talk to it.
type Target struct {
	// Address is the master address as configured: a bare host, host:port, or a URL.
	Address string

	// GRPCPort is the TCP port the master listens on.
	GRPCPort int

	// GossipPort is the memberlist UDP/TCP port.
	GossipPort int

	// TLSEnabled and CACFile mirror the node's config so the probe tests exactly what the worker
	// would use, rather than assuming.
	TLSEnabled bool
	CAFile     string

	// DialTimeout bounds the TCP probe. Three seconds is long enough for a WAN link and short
	// enough that a full battery of checks against a dead cluster still finishes quickly.
	DialTimeout time.Duration
}

// defaultTimeout is used when the caller does not set one.
const defaultTimeout = 3 * time.Second

func (t Target) timeout() time.Duration {
	if t.DialTimeout > 0 {
		return t.DialTimeout
	}
	return defaultTimeout
}

// host strips a port or URL wrapper from the configured address.
//
// Tasch accepts master_addrs entries as host, host:port and http://host:port, and the probes need
// the bare host for DNS; getting this wrong makes the first check fail with a confusing
// "no such host: https://master:8080".
func (t Target) host() string {
	return HostOnly(t.Address)
}

// HostOnly strips a scheme and port from an address.
func HostOnly(addr string) string {
	s := strings.TrimSpace(addr)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			s = u.Host
		}
	}
	if strings.Contains(s, "%") { // IPv6 zone, e.g. fe80::1%eth0
		return s
	}
	if host, port, err := net.SplitHostPort(s); err == nil && port != "" {
		return host
	}
	if strings.Count(s, ":") > 1 { // bare IPv6 literal
		return strings.Trim(s, "[]")
	}
	return s
}

// CheckDNS resolves the master's hostname.
//
// DNS is checked first because every later failure is misleading when it is the cause: a
// domain-joined Windows host trying to reach a short hostname in a different forest gets
// "no such host", and the operator then debugges a firewall that was never involved.
func CheckDNS(t Target) Result {
	host := t.host()
	res := Result{Name: "DNS", Detail: host}
	switch {
	case host == "":
		res.Status = StatusFail
		res.Kind = FailureConfig
		res.Detail = "no master address configured"
		res.Hint = "Set master_addr in the config, or pass --master-addr."
		return res
	case net.ParseIP(host) != nil:
		res.Status = StatusSkip
		res.Detail = host + " is an IP address, nothing to resolve"
		return res
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), t.timeout())
	defer cancel()

	var r net.Resolver
	addrs, err := r.LookupHost(ctx, host)
	res.Duration = time.Since(start)
	if err != nil {
		res.Status = StatusFail
		res.Kind = FailureDNS
		res.Detail = err.Error()
		res.Hint = dnsHint(host)
		return res
	}
	res.Status = StatusOK
	res.Detail = fmt.Sprintf("%s -> %s (%s)", host, strings.Join(addrs, ", "), res.Duration.Round(time.Millisecond))
	return res
}

// dnsHint explains what a failed lookup usually means on each platform.
func dnsHint(host string) string {
	if strings.Count(host, ".") == 0 {
		return fmt.Sprintf("Try the fully qualified name (e.g. %s.example.com).\n"+
			"A short name only resolves inside the DNS suffix of the domain the machine is joined to,\n"+
			"which is why a Windows host often cannot resolve a Linux master by bare hostname.\n"+
			"Check with: nslookup %s", host, host)
	}
	return fmt.Sprintf("Check with: nslookup %s\n"+
		"If this machine uses a different DNS server than the master does, use an IP address or add\n"+
		"an entry to the hosts file.", host)
}

// CheckTCPPort dials the master's gRPC port.
func CheckTCPPort(t Target) Result {
	host := t.host()
	if host == "" {
		return Result{Name: "TCP gRPC", Status: StatusFail, Kind: FailureConfig, Detail: "no master address"}
	}
	addr := net.JoinHostPort(host, fmt.Sprint(t.GRPCPort))
	res := Result{Name: "TCP gRPC", Detail: addr}

	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, t.timeout())
	res.Duration = time.Since(start)
	if err != nil {
		res.Kind = FailurePort
		res.Detail = err.Error()
		res.Hint = tcpHint(host, t.GRPCPort, err.Error())
		res.Status = StatusFail
		return res
	}
	_ = conn.Close()
	res.Status = StatusOK
	res.Detail = fmt.Sprintf("%s reachable (%s)", addr, res.Duration.Round(time.Millisecond))
	return res
}

// tcpHint separates "nothing is listening" from "a firewall dropped the packets", which read very
// differently and live on different machines.
func tcpHint(host string, port int, err string) string {
	msg := strings.ToLower(err)
	// Windows reports a refused connection as "actively refused it" rather than "connection refused",
	// and the distinction between refused (nothing listening) and timed out (dropped by a firewall) is
	// the whole point of the hint, so both spellings have to match.
	switch {
	case strings.Contains(msg, "refused"):
		return fmt.Sprintf("Nothing is listening on %s:%d. The master is not running, or is bound to\n"+
			"127.0.0.1 only. On the master, check `tasch service status` and that the gRPC port is not\n"+
			"bound to loopback.", host, port)
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "no route") ||
		strings.Contains(msg, "unreachable"):
		return fmt.Sprintf("Packets to %s:%d were dropped rather than refused, which is a firewall, not\n"+
			"a stopped service. Open TCP %d inbound ON THE MASTER (%s), not on this machine:\n"+
			"  Windows master:  New-NetFirewallRule -DisplayName \"Tasch gRPC\" -Direction Inbound `\n"+
			"                     -Protocol TCP -LocalPort %d -RemoteAddress <this node's subnet> -Action Allow\n"+
			"  Linux master:    sudo firewall-cmd --add-port=%d/tcp --permanent && sudo firewall-cmd --reload\n"+
			"Test from here with: Test-NetConnection %s -Port %d",
			host, port, port, host, port, port, host, port)
	default:
		return fmt.Sprintf("Test the port from here: Test-NetConnection %s -Port %d", host, port)
	}
}

// CheckGossipUDP probes the memberlist port.
//
// UDP gives no error when a firewall silently drops the datagram, so the only signal is a reply.
// memberlist answers a ping on the same UDP port, which makes a real round trip possible; when no
// reply arrives the master may still be fine and this node simply cannot send to it, which is why
// the check warns rather than fails if TCP reached the master happily.
func CheckGossipUDP(t Target) Result {
	host := t.host()
	if host == "" {
		return Result{Name: "Gossip UDP", Status: StatusFail, Kind: FailureConfig, Detail: "no master address"}
	}
	addr := net.JoinHostPort(host, fmt.Sprint(t.GossipPort))
	res := Result{Name: "Gossip UDP", Detail: addr}

	start := time.Now()
	conn, err := net.DialTimeout("udp", addr, t.timeout())
	if err != nil {
		res.Duration = time.Since(start)
		res.Status = StatusWarn
		res.Kind = FailureGossip
		res.Detail = err.Error()
		res.Hint = gossipUDPHint(host, t.GossipPort)
		return res
	}
	defer func() { _ = conn.Close() }()

	// A zero-length payload is ignored by memberlist but still exercises the path; the reply we
	// actually want is whatever the peer sends back, so any traffic proves bidirectional reachability.
	deadline := time.Now().Add(2 * time.Second)
	if err := conn.SetDeadline(deadline); err != nil {
		return Result{Name: "Gossip UDP", Status: StatusSkip, Detail: "cannot set a deadline on the probe socket"}
	}
	_, _ = conn.Write([]byte{0})

	buf := make([]byte, 512)
	_, err = conn.Read(buf)
	res.Duration = time.Since(start)
	if err != nil {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			res.Status = StatusWarn
			res.Kind = FailureGossip
			res.Detail = "no reply within 2s (UDP is silent when dropped, so this is not proof of failure)"
			res.Hint = gossipUDPHint(host, t.GossipPort)
			return res
		}
		res.Status = StatusWarn
		res.Kind = FailureGossip
		res.Detail = err.Error()
		res.Hint = gossipUDPHint(host, t.GossipPort)
		return res
	}
	res.Status = StatusOK
	res.Detail = fmt.Sprintf("%s replied (%s)", addr, res.Duration.Round(time.Millisecond))
	return res
}

func gossipUDPHint(host string, port int) string {
	return fmt.Sprintf("Inbound UDP %d is most often blocked by the *master's* firewall. On the master:\n"+
		"  Windows: New-NetFirewallRule -DisplayName \"Tasch Gossip\" -Direction Inbound -Protocol UDP `\n"+
		"             -LocalPort %d -RemoteAddress <this node's subnet> -Action Allow -Profile Domain,Private\n"+
		"  Linux:   sudo firewall-cmd --add-port=%d/udp --permanent && sudo firewall-cmd --reload\n"+
		"Scope the rule to the cluster's subnet rather than Any: gossip is unauthenticated unless\n"+
		"gossip.encryption_key is set, so an open rule is also an open invitation to join.\n"+
		"Run `tasch firewall show` on this machine to see these rules and `tasch firewall open` to add them.", port, port, port)
}

// CheckTLS connects with the configured CA and reports certificate problems in readable form.
func CheckTLS(t Target) Result {
	host := t.host()
	res := Result{Name: "TLS", Detail: host}
	if !t.TLSEnabled {
		res.Status = StatusSkip
		res.Detail = "TLS is disabled on this node"
		return res
	}
	addr := net.JoinHostPort(host, fmt.Sprint(t.GRPCPort))
	res.Detail = addr

	pool, err := loadCA(t.CAFile)
	if err != nil {
		res.Status = StatusFail
		res.Kind = FailureTLS
		res.Detail = err.Error()
		res.Hint = "The CA file must exist and contain the certificate that signed the master's cert."
		return res
	}

	start := time.Now()
	conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12})
	res.Duration = time.Since(start)
	if err != nil {
		res.Status = StatusFail
		res.Kind = FailureTLS
		res.Detail = err.Error()
		res.Hint = tlsHint(host, t.CAFile, err)
		return res
	}
	defer func() { _ = conn.Close() }()

	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		res.Status = StatusFail
		res.Kind = FailureTLS
		res.Detail = "the master presented no certificate"
		return res
	}
	leaf := certs[0]
	res.Status = StatusOK
	res.Detail = fmt.Sprintf("%s, issued by %s, expires %s",
		leaf.Subject.CommonName, issuerName(leaf), leaf.NotAfter.Format("2006-01-02"))
	if days := time.Until(leaf.NotAfter); days < 14*24*time.Hour {
		res.Status = StatusWarn
		res.Detail += fmt.Sprintf(" (expires in %s)", days.Round(24*time.Hour))
		res.Hint = "Renew the certificate before it expires; workers stop being able to reach the master the moment it does."
	}
	return res
}

func loadCA(path string) (*x509.CertPool, error) {
	if path == "" {
		return nil, fmt.Errorf("tls.ca_file is not set; the CLI and worker need it to verify the master")
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read tls.ca_file %s: %w", path, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s contains no PEM certificate", path)
	}
	return pool, nil
}

func tlsHint(host, caFile string, err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "certificate is valid for") || strings.Contains(msg, "hostname"):
		return fmt.Sprintf("The master's certificate does not name %q. Issue it with a SAN for the address\n"+
			"workers actually use, or point master_addrs at a name that is in the certificate.", host)
	case strings.Contains(msg, "signed by unknown authority"):
		return fmt.Sprintf("tls.ca_file (%s) is not the CA that signed the master's certificate.\n"+
			"Copy the CA the master was issued from, or the full chain, to that path.", caFile)
	case strings.Contains(msg, "expired") || strings.Contains(msg, "not yet valid"):
		return "A clock or certificate problem. Check the time on BOTH machines (`tasch doctor` checks this node)\n" +
			"and the certificate's validity window."
	default:
		return "Confirm the master serves TLS on this port and that tls.ca_file is the right CA."
	}
}

func issuerName(c *x509.Certificate) string {
	if c.Issuer.CommonName != "" {
		return c.Issuer.CommonName
	}
	return "an unknown issuer"
}

// Run performs the standard battery of checks against one master.
func Run(t Target) *Report {
	rep := &Report{}
	dns := CheckDNS(t)
	rep.Add(dns)

	// A failed lookup makes every later address-based probe meaningless, so stop here with the DNS
	// answer rather than reporting four failures caused by one.
	if dns.Status == StatusFail {
		rep.Add(Result{Name: "TCP gRPC", Status: StatusSkip, Detail: "skipped because DNS failed"})
		rep.Add(Result{Name: "Gossip UDP", Status: StatusSkip, Detail: "skipped because DNS failed"})
		return rep
	}

	rep.Add(CheckTCPPort(t))
	rep.Add(CheckGossipUDP(t))
	rep.Add(CheckTLS(t))
	rep.Add(CheckTimeSync())
	return rep
}
