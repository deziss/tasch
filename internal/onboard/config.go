package onboard

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/deziss/tasch/internal/config"
)

// TargetFromConfig builds the probe target for one of this node's masters.
func TargetFromConfig(cfg *config.Config, masterAddr string) Target {
	if masterAddr == "" {
		addrs := cfg.GRPCAddrs()
		if len(addrs) > 0 {
			masterAddr = addrs[0]
		} else {
			masterAddr = cfg.MasterAddr
		}
	}
	t := Target{
		Address:     masterAddr,
		GRPCPort:    cfg.Ports.GRPC,
		GossipPort:  cfg.Ports.Gossip,
		TLSEnabled:  cfg.TLS.Enabled,
		CAFile:      cfg.TLS.CAFile,
		DialTimeout: 3 * time.Second,
	}
	// An address that names a port overrides the configured one. Someone passing
	// `--master other-host:50052` is checking that endpoint specifically, and silently probing the
	// configured port instead would report a healthy master where there is none.
	if p := PortOf(masterAddr); p > 0 {
		t.GRPCPort = p
	}
	return t
}

// PortOf returns the port an address names, or 0 when it names none.
func PortOf(addr string) int {
	s := strings.TrimSpace(addr)
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return 0
		}
		s = u.Host
	}
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return 0
	}
	return p
}

// MasterHosts returns the distinct hostnames or addresses this node talks to as masters, so the
// doctor checks each one rather than only the first.
func MasterHosts(cfg *config.Config) []string {
	addrs := cfg.GRPCAddrs()
	out := make([]string, 0, len(addrs))
	seen := map[string]bool{}
	for _, a := range addrs {
		h := HostOnly(a)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, a)
	}
	return out
}

// DefaultScope derives the scope a firewall rule should use from this node's own address.
//
// The subnet this node itself is on is the honest default: it is the subnet the master is reachable
// on, so a rule scoped to it admits the master and the node's peers without admitting the world. An
// operator with a wider topology passes --subnet explicitly.
func DefaultScope() (Scope, error) {
	subnet, err := LocalSubnet()
	if err != nil {
		return Scope{}, err
	}
	return Scope{Subnets: []string{subnet}}, nil
}

// LocalSubnet returns the CIDR of this host's primary network.
//
// IPv4 is preferred when both families are present: a cluster's master address is IPv4 in almost every
// deployment, and a rule scoped to the host's IPv6 prefix while the master is reached over IPv4 would
// admit the master's traffic nowhere. A /24 is assumed for IPv4 rather than the interface mask - being
// one octet narrower than reality only means an extra cluster host needs the rule widened, whereas
// being wider would open the node further than necessary.
func LocalSubnet() (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("listing this host's interfaces: %w", err)
	}

	var addrs []net.Addr
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		ifaceAddrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		addrs = append(addrs, ifaceAddrs...)
	}

	return chooseSubnet(addrs)
}

// chooseSubnet picks the network a cluster peer is most likely to be reached from out of addrs,
// which are the addresses of this host's interfaces.
func chooseSubnet(addrs []net.Addr) (string, error) {
	var v4, v6 string
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || len(ipnet.IP) == 0 {
			continue
		}
		if ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() || ipnet.IP.IsUnspecified() {
			continue
		}

		if ip := ipnet.IP.To4(); ip != nil {
			// Skip APIPA (169.254/16): a host whose only IPv4 address is auto-assigned is not on the
			// cluster's network at all, and a rule scoped to that /24 admits nobody.
			if ip[0] == 169 && ip[1] == 254 {
				continue
			}
			if v4 == "" {
				v4 = net.IPv4(ip[0], ip[1], ip[2], 0).String() + "/24"
			}
			continue
		}

		if v6 == "" {
			// IPv6 keeps the interface's own prefix length, which is authoritative for v6.
			ones, bits := ipnet.Mask.Size()
			if ones == 0 && bits == 0 {
				ones = 64
			}
			network := ipnet.IP.Mask(ipnet.Mask)
			if network == nil {
				network = ipnet.IP.Mask(net.CIDRMask(ones, 128))
			}
			if network == nil {
				return "", fmt.Errorf("interface address %s has an unusable prefix length %d", ipnet, ones)
			}
			v6 = network.String() + "/" + strconv.Itoa(ones)
		}
	}

	switch {
	case v4 != "":
		return v4, nil
	case v6 != "":
		return v6, nil
	default:
		return "", fmt.Errorf("this host has no usable non-loopback address; pass --subnet explicitly")
	}
}
