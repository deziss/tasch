package onboard

import (
	"net"
	"strings"
	"testing"

	"github.com/deziss/tasch/internal/config"
)

// baseCfg is a config with the ports a default deployment uses, so tests can state only what a case
// is about.
func baseCfg() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Ports.GRPC = 50051
	cfg.Ports.Gossip = 50052
	cfg.MasterAddr = "master01"
	return cfg
}

func TestPortOf(t *testing.T) {
	tests := []struct {
		addr string
		want int
	}{
		{"10.0.0.5:50052", 50052},
		{"master01:50051", 50051},
		{"master01", 0},
		{"http://master01:9090", 9090},
		{"http://master01", 0},
		{"[::1]:50051", 50051},
		{"::1", 0},
		{"10.0.0.5:0", 0},
		{"10.0.0.5:99999", 0},
		{"10.0.0.5:notaport", 0},
		{"", 0},
	}
	for _, tc := range tests {
		if got := PortOf(tc.addr); got != tc.want {
			t.Errorf("PortOf(%q) = %d, want %d", tc.addr, got, tc.want)
		}
	}
}

func TestTargetFromConfigAddressPortWins(t *testing.T) {
	cfg := baseCfg()
	cfg.Ports.GRPC = 50051

	target := TargetFromConfig(cfg, "master01:50052")
	if target.GRPCPort != 50052 {
		t.Errorf("GRPCPort = %d, want 50052 (the address's own port must win)", target.GRPCPort)
	}
	if got := target.host(); got != "master01" {
		t.Errorf("host() = %q, want master01", got)
	}
}

func TestTargetFromConfigKeepsConfiguredPort(t *testing.T) {
	cfg := baseCfg()
	cfg.Ports.GRPC = 50051

	target := TargetFromConfig(cfg, "master01")
	if target.GRPCPort != 50051 {
		t.Errorf("GRPCPort = %d, want the configured 50051", target.GRPCPort)
	}
	if target.GossipPort != 50052 {
		t.Errorf("GossipPort = %d, want the configured 50052", target.GossipPort)
	}
}

func TestTargetFromConfigUsesConfiguredMaster(t *testing.T) {
	cfg := baseCfg()

	// With no explicit address the target comes from the config's own master list, which is
	// host:port; probes strip the port via host().
	target := TargetFromConfig(cfg, "")
	if got := target.host(); got != "master01" {
		t.Errorf("host() = %q, want the configured master01", got)
	}
}

func TestChooseSubnet(t *testing.T) {
	tests := []struct {
		name    string
		cidrs   []string
		want    string
		wantErr string
	}{
		{
			name:  "IPv4 preferred over IPv6",
			cidrs: []string{"2001:db8::42/64", "10.20.30.44/24"},
			want:  "10.20.30.0/24",
		},
		{
			name:  "IPv6 used when it is all there is",
			cidrs: []string{"2001:db8::42/56"},
			want:  "2001:db8::/56",
		},
		{
			name:  "APIPA skipped",
			cidrs: []string{"169.254.9.9/16", "10.20.30.44/24"},
			want:  "10.20.30.0/24",
		},
		{
			name:    "only APIPA is unusable",
			cidrs:   []string{"169.254.9.9/16"},
			wantErr: "no usable",
		},
		{
			name:    "loopback is unusable",
			cidrs:   []string{"127.0.0.1/8"},
			wantErr: "no usable",
		},
		{
			name:  "first usable IPv4 wins",
			cidrs: []string{"10.20.30.44/24", "192.168.5.6/24"},
			want:  "10.20.30.0/24",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var addrs []net.Addr
			for _, c := range tc.cidrs {
				ip, ipnet, err := net.ParseCIDR(c)
				if err != nil {
					t.Fatalf("bad test CIDR %q: %v", c, err)
				}
				// The mask must come from the parsed network, matching what net.Interfaces returns.
				ipnet.IP = ip
				addrs = append(addrs, ipnet)
			}

			got, err := chooseSubnet(addrs)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("chooseSubnet(%v) err = %v, want one containing %q", tc.cidrs, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("chooseSubnet(%v) unexpected error: %v", tc.cidrs, err)
			}
			if got != tc.want {
				t.Errorf("chooseSubnet(%v) = %q, want %q", tc.cidrs, got, tc.want)
			}
		})
	}
}

func TestLocalSubnetIsUsable(t *testing.T) {
	// Whatever this host has, the answer must be a valid CIDR and never a link-local network,
	// which would scope the firewall rule to a subnet nothing is on.
	subnet, err := LocalSubnet()
	if err != nil {
		t.Skipf("host has no usable address: %v", err)
	}
	_, ipnet, err := net.ParseCIDR(subnet)
	if err != nil {
		t.Fatalf("LocalSubnet returned an unparsable CIDR %q: %v", subnet, err)
	}
	if ipnet.IP.IsLinkLocalUnicast() || ipnet.IP.IsLoopback() {
		t.Errorf("LocalSubnet = %q, which is not a network cluster peers live on", subnet)
	}
}
