//go:build !windows && !linux

package onboard

import "fmt"

// FirewallSupported reports whether this platform can open ports from the CLI. macOS ships with
// /usr/sbin/socketfilter and pf, neither of which Tasch manages: a laptop node should be configured
// by its owner, and an unexpected firewall edit on a workstation is worse than a manual step.
func FirewallSupported() bool { return false }

// FirewallPlan describes the ports to open, for display only on this platform.
type FirewallPlan struct {
	Rules []FirewallRule
	Scope Scope
}

// FirewallRule is one inbound allow rule.
type FirewallRule struct {
	DisplayName string
	Description string
	Protocol    string
	Port        int
	RemoteArgs  []string
}

// PlanFirewall builds the list of ports an operator needs to open by hand.
func PlanFirewall(ports []ServicePort, scope Scope) (FirewallPlan, error) {
	if err := scope.Validate(); err != nil {
		return FirewallPlan{}, err
	}
	plan := FirewallPlan{Scope: scope}
	for _, p := range ports {
		plan.Rules = append(plan.Rules, FirewallRule{
			DisplayName: fmt.Sprintf("%s (%s %d)", p.Service, p.Protocol, p.Port),
			Description: fmt.Sprintf("Tasch inbound %s for %s, scoped to %s", p.Protocol, p.Service, scope),
			Protocol:    p.Protocol,
			Port:        p.Port,
			RemoteArgs:  scope.Subnets,
		})
	}
	return plan, nil
}

// Commands returns what would need to be run; this platform has no supported way to apply them.
func (p FirewallPlan) Commands() []string { return nil }

// ApplyFirewall reports that the platform is unsupported.
func ApplyFirewall(plan FirewallPlan) error {
	return fmt.Errorf("this platform has no firewall integration; open these ports manually: %s", describe(plan))
}

// RemoveFirewall reports that the platform is unsupported.
func RemoveFirewall(plan FirewallPlan) error {
	_, _ = plan, 0
	return fmt.Errorf("this platform has no firewall integration")
}

// ListFirewall returns nothing here.
func ListFirewall() ([]string, error) { return nil, nil }

func describe(p FirewallPlan) string {
	out := ""
	for i, r := range p.Rules {
		if i > 0 {
			out += ", "
		}
		out += fmt.Sprintf("%s/%d", r.Protocol, r.Port)
	}
	return out
}
