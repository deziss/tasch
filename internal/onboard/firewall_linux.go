//go:build linux

package onboard

import (
	"errors"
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
func PlanFirewall(ports []ServicePort, scope Scope) (FirewallPlan, error) {
	if err := scope.Validate(); err != nil {
		return FirewallPlan{}, err
	}
	remote := scope.Subnets
	if scope.AllowAny {
		remote = nil
	}
	plan := FirewallPlan{Scope: scope}
	seen := map[string]bool{}
	for _, p := range ports {
		key := strings.ToLower(p.Protocol) + "/" + fmt.Sprint(p.Port)
		if seen[key] {
			continue
		}
		seen[key] = true
		plan.Rules = append(plan.Rules, FirewallRule{
			DisplayName: fmt.Sprintf("tasch-%s-%s-%d", slug(p.Service), strings.ToLower(p.Protocol), p.Port),
			Description: fmt.Sprintf("Tasch inbound %s for %s, scoped to %s",
				p.Protocol, p.Service, scope),
			Protocol:   strings.ToLower(p.Protocol),
			Port:       p.Port,
			RemoteArgs: remote,
		})
	}
	return plan, nil
}

// Commands returns the shell commands that create each rule, for an operator who would rather run
// them by hand.
//
// firewalld rich rules are emitted because they are the only supported way to scope a port to a
// source address; the plain `--add-port` form opens it to everyone.
func (p FirewallPlan) Commands() []string {
	var out []string
	for _, r := range p.Rules {
		if len(r.RemoteArgs) == 0 {
			out = append(out, fmt.Sprintf("firewall-cmd --permanent --add-port=%d/%s", r.Port, r.Protocol))
			continue
		}
		for _, src := range r.RemoteArgs {
			out = append(out, fmt.Sprintf(
				"firewall-cmd --permanent --add-rich-rule='rule family=\"ipv4\" source address=\"%s\" port port=\"%d\" protocol=\"%s\" accept'",
				src, r.Port, r.Protocol))
		}
	}
	if len(out) > 0 {
		out = append(out, "firewall-cmd --reload")
	}
	return out
}

// ApplyFirewall creates the rules using whichever firewall manager this distribution runs.
func ApplyFirewall(plan FirewallPlan) error {
	if _, err := exec.LookPath("firewall-cmd"); err == nil {
		return applyFirewalld(plan)
	}
	if _, err := exec.LookPath("nft"); err == nil {
		return errors.New("this host uses nftables directly; Tasch will not guess where in your rule set to " +
			"insert cluster ports. Add these yourself:\n  " + strings.Join(plan.Commands(), "\n  "))
	}
	if _, err := exec.LookPath("iptables"); err == nil {
		return errors.New("this host uses raw iptables; Tasch will not modify it automatically, as a bad " +
			"INSERT order can lock out SSH. Add these ACCEPT rules before your REJECT rules:\n  " +
			strings.Join(iptablesCommands(plan), "\n  "))
	}
	return errors.New("no supported firewall manager found (firewall-cmd, nft or iptables); " +
		"if nothing is filtering packets here, the ports are already open")
}

func applyFirewalld(plan FirewallPlan) error {
	changed := false
	for _, line := range plan.Commands() {
		if line == "firewall-cmd --reload" {
			continue
		}
		fields := strings.Fields(line)
		args := fields[1:]
		// --add-rich-rule takes its rule as one argument, which strings.Fields has split. Rejoin it.
		if i := indexOf(args, "--add-rich-rule"); i >= 0 && len(args) > i+1 {
			rule := strings.Join(args[i+1:], " ")
			args = append(args[:i], "--add-rich-rule="+strings.Trim(rule, "'"))
		}
		out, err := exec.Command("firewall-cmd", args...).CombinedOutput()
		text := strings.TrimSpace(string(out))
		if err != nil {
			if isPermissionDenied(text) {
				return fmt.Errorf("firewalld refused the change because this is not root.\n"+
					"Re-run with sudo, or run these commands:\n  %s", strings.Join(plan.Commands(), "\n  "))
			}
			if text != "" && !strings.Contains(strings.ToLower(text), "already") {
				return fmt.Errorf("firewall-cmd failed: %w\n%s", err, text)
			}
			continue
		}
		changed = true
	}
	if !changed {
		return nil
	}
	if out, err := exec.Command("firewall-cmd", "--reload").CombinedOutput(); err != nil {
		return fmt.Errorf("reload failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	fmt.Println("firewalld rules added and reloaded.")
	return nil
}

func iptablesCommands(plan FirewallPlan) []string {
	var out []string
	for _, r := range plan.Rules {
		sources := r.RemoteArgs
		if len(sources) == 0 {
			sources = []string{""}
		}
		for _, src := range sources {
			cmd := fmt.Sprintf("iptables -I INPUT -p %s --dport %d", r.Protocol, r.Port)
			if src != "" {
				cmd += " -s " + src
			}
			out = append(out, cmd+" -j ACCEPT")
		}
	}
	return out
}

// RemoveFirewall deletes the rules a plain `--add-port` created. Rich rules are left alone, since
// deleting rules this tool did not create is worse than leaving one behind.
func RemoveFirewall(plan FirewallPlan) error {
	for _, line := range plan.Commands() {
		if line == "firewall-cmd --reload" {
			continue
		}
		if strings.Contains(line, "add-rich-rule") {
			continue
		}
		fields := strings.Fields(line)
		args := append([]string{"--permanent"}, strings.Replace(fields[2], "--add-", "--remove-", 1))
		_ = exec.Command("firewall-cmd", args...).Run()
	}
	_ = exec.Command("firewall-cmd", "--reload").Run()
	return nil
}

// ListFirewall reports the Tasch-related rules already present.
func ListFirewall() ([]string, error) {
	out, err := exec.Command("firewall-cmd", "--list-all").Output()
	if err != nil {
		return nil, err
	}
	var rules []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "port:") || strings.HasPrefix(line, "rich rules:") {
			rules = append(rules, line)
		}
	}
	return rules, nil
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

func slug(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, " ", "-"))
}
