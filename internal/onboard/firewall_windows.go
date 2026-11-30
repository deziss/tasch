//go:build windows

package onboard

import (
	"fmt"
	"os/exec"
	"strings"
)

// FirewallSupported reports whether this platform can open ports from the CLI.
func FirewallSupported() bool { return true }

// FirewallPlan describes the rules Tasch wants open, without running anything.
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

// PlanFirewall builds the rule set for the given ports and scope.
//
// Rules are scoped to the Domain and Private profiles and deliberately not to Public. Opening a
// scheduler on the Public profile means the rule still applies when the laptop joins an untrusted
// network, which is precisely when a cluster port must not be reachable.
func PlanFirewall(ports []ServicePort, scope Scope) (FirewallPlan, error) {
	if err := scope.Validate(); err != nil {
		return FirewallPlan{}, err
	}
	remote := remoteArgs(scope)

	plan := FirewallPlan{Scope: scope}
	seen := map[string]bool{}
	for _, p := range ports {
		key := p.Protocol + "/" + fmt.Sprint(p.Port)
		if seen[key] {
			continue
		}
		seen[key] = true
		plan.Rules = append(plan.Rules, FirewallRule{
			DisplayName: fmt.Sprintf("%s (%s %d)", p.Service, p.Protocol, p.Port),
			Description: fmt.Sprintf("Tasch distributed scheduler inbound %s traffic for %s. Scoped to %s.",
				p.Protocol, p.Service, scope),
			Protocol:   p.Protocol,
			Port:       p.Port,
			RemoteArgs: remote,
		})
	}
	return plan, nil
}

func remoteArgs(scope Scope) []string {
	if scope.AllowAny {
		return []string{"Any"}
	}
	return scope.Subnets
}

// Commands returns the PowerShell needed to create each rule, which doubles as the instructions for
// an operator who would rather run them by hand than have Tasch touch the firewall.
func (p FirewallPlan) Commands() []string {
	out := make([]string, 0, len(p.Rules))
	for _, r := range p.Rules {
		var b strings.Builder
		fmt.Fprintf(&b, "New-NetFirewallRule -DisplayName %q -Direction Inbound -Action Allow", r.DisplayName)
		fmt.Fprintf(&b, " -Protocol %s -LocalPort %d", r.Protocol, r.Port)
		fmt.Fprintf(&b, " -RemoteAddress %s", strings.Join(r.RemoteArgs, ","))
		b.WriteString(" -Profile Domain,Private")
		out = append(out, b.String())
	}
	return out
}

// ApplyFirewall creates the rules. It must run elevated; a non-elevated call returns the error from
// the firewall API plus the commands, so the operator can paste them into an elevated prompt.
func ApplyFirewall(plan FirewallPlan) error {
	pwsh := powershellExe()
	if pwsh == "" {
		return fmt.Errorf("PowerShell was not found; create these rules manually:\n  %s",
			strings.Join(plan.Commands(), "\n  "))
	}

	// One process for all rules: each PowerShell start-up costs a few hundred milliseconds, and the
	// rules should succeed or fail together rather than leaving half a cluster open.
	var script strings.Builder
	for _, r := range plan.Rules {
		fmt.Fprintf(&script, "New-NetFirewallRule -DisplayName %q -Direction Inbound -Action Allow "+
			"-Protocol %s -LocalPort %d -RemoteAddress %s -Profile Domain,Private | Out-Null\n",
			r.DisplayName, r.Protocol, r.Port, strings.Join(r.RemoteArgs, ","))
		fmt.Fprintf(&script, "Write-Output %q\n", "created: "+r.DisplayName)
	}

	cmd := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-Command", script.String())
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if isPermissionDenied(text) {
			return fmt.Errorf("the firewall refused the change because this prompt is not elevated.\n"+
				"Re-run from \"Run as administrator\", or run these commands there:\n  %s",
				strings.Join(plan.Commands(), "\n  "))
		}
		if text != "" {
			return fmt.Errorf("creating firewall rules: %w\n%s", err, text)
		}
		return fmt.Errorf("creating firewall rules: %w", err)
	}
	if text != "" {
		fmt.Println(text)
	}
	return nil
}

// RemoveFirewall deletes the rules Tasch created, matched by display name.
func RemoveFirewall(plan FirewallPlan) error {
	pwsh := powershellExe()
	if pwsh == "" {
		return fmt.Errorf("PowerShell was not found")
	}
	var script strings.Builder
	for _, r := range plan.Rules {
		fmt.Fprintf(&script, "Remove-NetFirewallRule -DisplayName %q -ErrorAction SilentlyContinue\n", r.DisplayName)
	}
	cmd := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-Command", script.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("removing firewall rules: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ListFirewall reports which Tasch rules already exist, so `doctor` can say whether the fix was
// applied rather than guessing from a timeout.
func ListFirewall() ([]string, error) {
	pwsh := powershellExe()
	if pwsh == "" {
		return nil, fmt.Errorf("PowerShell was not found")
	}
	cmd := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-Command",
		"Get-NetFirewallRule -DisplayName 'Tasch*' | ForEach-Object { $_.DisplayName + '|' + $_.Enabled }")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var rules []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			rules = append(rules, line)
		}
	}
	return rules, nil
}
