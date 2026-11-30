package setup

import (
	"runtime"
	"strings"
	"testing"

	"github.com/deziss/tasch/internal/config"
)

func nodeCfg() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Role = "both"
	cfg.NodeName = "node01"
	cfg.MasterAddr = "10.1.2.3"
	cfg.Ports.Gossip = 7946
	cfg.Ports.GRPC = 50051
	cfg.Ports.Metrics = 9090
	cfg.MetricsBind = "127.0.0.1:9090"

	return cfg
}

func TestNextStepsCoversTheThingsThatActuallyBreak(t *testing.T) {
	out := NextSteps(nodeCfg())

	for _, want := range []string{
		"tasch start",
		"tasch doctor",
		"tasch firewall open",
		"service",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("NextSteps output is missing %q:\n%s", want, out)
		}
	}
}

func TestNextStepsScopesFirewallRules(t *testing.T) {
	// The rules the wizard prints are the same ones `tasch firewall show` prints, so they must be
	// scoped. An unscoped rule is the outcome this whole path is meant to prevent.
	out := NextSteps(nodeCfg())

	if strings.Contains(out, "-RemoteAddress Any") || strings.Contains(out, "any source") {
		t.Errorf("NextSteps offered an unscoped firewall rule:\n%s", out)
	}
	if !strings.Contains(out, "/24") && !strings.Contains(out, "--subnet") {
		t.Errorf("NextSteps offered rules with no subnet in them:\n%s", out)
	}
}

func TestNextStepsPlatformSpecificServiceHint(t *testing.T) {
	out := NextSteps(nodeCfg())

	switch runtime.GOOS {
	case "windows":
		if !strings.Contains(out, "tasch service install") {
			t.Errorf("Windows guidance should use the built-in service installer:\n%s", out)
		}
	case "linux":
		// The shipped unit delegates the cgroup controllers; a generated unit would not.
		if !strings.Contains(out, "packaging/tasch.service") {
			t.Errorf("Linux guidance should point at the shipped unit:\n%s", out)
		}
	}
}

func TestNextStepsSilentOnMetricsLoopback(t *testing.T) {
	cfg := nodeCfg()
	cfg.MetricsBind = "127.0.0.1:9090"

	out := NextSteps(cfg)
	if strings.Contains(out, "9090") {
		t.Errorf("a loopback-only metrics port needs no inbound rule:\n%s", out)
	}
}

func TestNextStepsIncludesMetricsWhenPublished(t *testing.T) {
	cfg := nodeCfg()
	cfg.MetricsBind = "0.0.0.0:9090"

	out := NextSteps(cfg)
	if !strings.Contains(out, "9090") {
		t.Errorf("a metrics port bound to all interfaces needs an inbound rule:\n%s", out)
	}
}

func TestServiceRequired(t *testing.T) {
	for _, role := range []string{"master", "worker", "both"} {
		cfg := nodeCfg()
		cfg.Role = role

		if !serviceRequired(cfg) {
			t.Errorf("serviceRequired(%s) = false", role)
		}
	}

	cfg := nodeCfg()
	cfg.Role = "client"
	if serviceRequired(cfg) {
		t.Error("serviceRequired(client) = true; a client has nothing to keep alive")
	}
}
