package setup

import (
	"fmt"
	"strings"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/onboard"
)

// NextSteps renders what an operator should do after `tasch setup` wrote a config.
//
// It exists because the setup wizard historically ended with "Start with: tasch start", which is the
// one instruction that is wrong most often: on Windows the inbound rules are missing, so the node
// joins and then silently never receives gossip, and a node started from a remote session dies when
// that session closes. Both are discovered hours later, from the master's node list.
//
// Firewall guidance is only shown for a node that will actually receive peer traffic, and the command
// text comes from the same planner `tasch firewall show` uses, so the wizard cannot drift from what
// the tool really does.
func NextSteps(cfg *config.Config) string {
	var b strings.Builder

	b.WriteString("\nNext steps\n")
	b.WriteString("  Start this node: tasch start\n")

	if serviceRequired(cfg) {
		b.WriteString("\n" + serviceInstallHint + "\n")
	}

	if rules := firewallGuidance(cfg); rules != "" {
		b.WriteString(rules)
	}

	b.WriteString("\n  Verify this node can reach its cluster: tasch doctor\n")

	return b.String()
}

// serviceRequired reports whether this node accepts work or schedules it, and so has something worth
// keeping alive across a logout.
func serviceRequired(cfg *config.Config) bool {
	switch cfg.Role {
	case "master", "worker", "both":
		return true
	default:
		return false
	}
}

// firewallGuidance returns the scoped inbound rules this node needs, or "" when it receives no peer
// traffic or this platform's firewall cannot be planned.
func firewallGuidance(cfg *config.Config) string {
	if !serviceRequired(cfg) {
		return ""
	}

	scope, err := onboard.DefaultScope()
	if err != nil {
		// No usable local subnet. Naming --subnet explicitly is the only honest advice; printing a
		// command with a made-up CIDR would get the operator a rule that admits nobody.
		return fmt.Sprintf("\n  Inbound rules are needed for gossip and gRPC, but this host has no usable\n" +
			"  network address to scope them to. Run: tasch firewall show --subnet <CIDR>\n")
	}

	// Metrics needs an inbound rule only when it is actually published on a real interface.
	metricsLoopback := cfg.MetricsBind == "" || strings.HasPrefix(cfg.MetricsBind, "127.") ||
		strings.HasPrefix(cfg.MetricsBind, "localhost")

	ports := onboard.RequiredPorts(cfg.Ports.Gossip, cfg.Ports.GRPC, cfg.Ports.Metrics, metricsLoopback)

	plan, err := onboard.PlanFirewall(ports, scope)
	if err != nil {
		return ""
	}

	lines := plan.Commands()
	if len(lines) == 0 {
		return ""
	}

	var b strings.Builder

	fmt.Fprintf(&b, "\n  Allow inbound cluster traffic from %s (needs administrator):\n", scope)
	for _, line := range lines {
		b.WriteString("      " + line + "\n")
	}

	b.WriteString("    Or run: tasch firewall open\n")

	return b.String()
}
