package onboard

import (
	"fmt"
	"net"
	"strings"
)

// ServicePort is one port Tasch needs reachable on a node.
type ServicePort struct {
	Service  string // "Gossip", "gRPC", "Metrics"
	Protocol string // "TCP" or "UDP"
	Port     int

	// Required is false for ports only some deployments use, e.g. metrics when it is bound to
	// loopback.
	Required bool
}

// RequiredPorts lists the inbound ports a node needs, given its config.
//
// The gossip port is listed as both TCP and UDP because memberlist uses UDP for the ping and carries
// TCP as a fallback; a rule that opens only one of them produces a node that joins and then silently
// fails to propagate state.
func RequiredPorts(gossipPort, grpcPort, metricsPort int, metricsLoopback bool) []ServicePort {
	ports := []ServicePort{
		{Service: "Tasch Gossip", Protocol: "UDP", Port: gossipPort, Required: true},
		{Service: "Tasch Gossip", Protocol: "TCP", Port: gossipPort, Required: true},
		{Service: "Tasch gRPC", Protocol: "TCP", Port: grpcPort, Required: true},
	}
	if !metricsLoopback && metricsPort > 0 {
		ports = append(ports, ServicePort{Service: "Tasch Metrics", Protocol: "TCP", Port: metricsPort, Required: false})
	}
	return ports
}

// Scope is who may reach the opened ports.
//
// The default is deliberately *not* "any": gossip is unauthenticated unless gossip.encryption_key is
// set, and the gRPC port executes arbitrary commands when auth is disabled. Opening either to the
// internet converts a scheduler misconfiguration into a remote-code-execution foothold, so a caller
// must ask for the wide scope explicitly.
type Scope struct {
	// Subnets are CIDR blocks or addresses allowed in. Required by default-scope rules.
	Subnets []string

	// AllowAny opens the rule to every source. Set only on a host already isolated by a network
	// firewall, which is the operator's call, not Tasch's default.
	AllowAny bool
}

// Validate rejects a scope that would open the node to everyone without saying so.
func (s Scope) Validate() error {
	if s.AllowAny && len(s.Subnets) > 0 {
		return fmt.Errorf("specify either a subnet scope or --allow-any, not both")
	}
	if s.AllowAny {
		return nil
	}
	if len(s.Subnets) == 0 {
		return fmt.Errorf("no source scope given. Pass the cluster's subnet, e.g. --subnet 10.0.0.0/24, " +
			"or --allow-any if this host is already behind a firewall")
	}
	for _, sub := range s.Subnets {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(sub)); err != nil {
			if ip := net.ParseIP(strings.TrimSpace(sub)); ip == nil {
				return fmt.Errorf("%q is neither a CIDR block (10.0.0.0/24) nor an address", sub)
			}
		}
	}
	return nil
}

// String renders the scope for display.
func (s Scope) String() string {
	if s.AllowAny {
		return "any source"
	}
	return strings.Join(s.Subnets, ", ")
}

// isPermissionDenied recognises the "you are not privileged" answer from a firewall tool, on any
// platform. It has to be shared because the same distinction - the change was refused for *why* it
// was refused - is the difference between "run this again as root" and "your firewall is broken", and
// both the Windows and Linux backends need to make it.
func isPermissionDenied(text string) bool {
	l := strings.ToLower(text)
	for _, marker := range []string{
		"access is denied", // Windows, non-elevated
		"0x80070005",       // E_ACCESSDENIED, which PowerShell sometimes prints instead of the text
		"not authorized",   // firewall-cmd on a polkit-restricted session
		"permission denied",
		"operation not permitted",
		"must be root",
	} {
		if strings.Contains(l, marker) {
			return true
		}
	}
	return false
}
