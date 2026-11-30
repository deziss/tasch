package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/onboard"
	"github.com/spf13/cobra"
)

// firewallCmd manages the inbound rules a node needs.
//
// It exists because the single most common cause of a node that "will not join" is a firewall, and the
// fix is five nearly-identical commands an operator retypes wrong. Tasch generates and, on Windows and
// firewalld, applies them - scoped to the cluster's subnet, never to Any, because the gossip port is
// unauthenticated unless gossip.encryption_key is set and the gRPC port executes commands when auth is
// disabled.
func firewallCmd(loadCfg func() *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "firewall",
		Short: "Show or manage the ports a Tasch node needs open",
		Long: `Show or manage the inbound firewall rules a Tasch node needs.

Rules are scoped to the cluster's subnet, not to any source. That is deliberate: gossip is
unauthenticated unless gossip.encryption_key is configured, and the gRPC port runs arbitrary commands
when auth is disabled, so a rule open to the internet turns a scheduler into an entry point.`,
	}

	var subnets []string
	var allowAny bool
	var metrics bool

	plan := func(cfg *config.Config) (onboard.FirewallPlan, error) {
		scope, err := scopeFrom(subnets, allowAny, cfg)
		if err != nil {
			return onboard.FirewallPlan{}, err
		}
		metricsLoopback := !metrics || strings.HasPrefix(cfg.MetricsBind, "127.") ||
			strings.HasPrefix(cfg.MetricsBind, "localhost")
		ports := onboard.RequiredPorts(cfg.Ports.Gossip, cfg.Ports.GRPC, cfg.Ports.Metrics, metricsLoopback)
		return onboard.PlanFirewall(ports, scope)
	}

	show := &cobra.Command{
		Use:   "show",
		Short: "Show the rules this node needs, without changing anything",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadCfg()
			p, err := plan(cfg)
			if err != nil {
				log.Fatalf("%v", err)
			}
			printFirewallPlan(p)
		},
	}

	open := &cobra.Command{
		Use:   "open",
		Short: "Create the inbound rules for this node",
		Long: `Create the inbound rules this node needs.

On Windows this must run from an elevated prompt. Nothing is opened on the Public firewall profile, so
a laptop on an untrusted network stays closed.`,
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadCfg()
			p, err := plan(cfg)
			if err != nil {
				log.Fatalf("%v", err)
			}
			if !onboard.FirewallSupported() {
				printFirewallPlan(p)
				return
			}
			printFirewallPlan(p)
			if err := onboard.ApplyFirewall(p); err != nil {
				log.Fatalf("%v", err)
			}
			fmt.Println("Done. Verify with: tasch doctor")
		},
	}

	closeCmd := &cobra.Command{
		Use:   "close",
		Short: "Remove the rules Tasch created",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadCfg()
			p, err := plan(cfg)
			if err != nil {
				log.Fatalf("%v", err)
			}
			if err := onboard.RemoveFirewall(p); err != nil {
				log.Fatalf("%v", err)
			}
			fmt.Println("Removed the Tasch rules this tool created. Rules added by hand were left alone.")
		},
	}

	var asJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List the Tasch firewall rules already present",
		Run: func(cmd *cobra.Command, args []string) {
			rules, err := onboard.ListFirewall()
			if err != nil {
				log.Fatalf("%v", err)
			}
			if asJSON {
				_ = json.NewEncoder(os.Stdout).Encode(rules)
				return
			}
			if len(rules) == 0 {
				fmt.Println("No Tasch firewall rules found.")
				return
			}
			for _, r := range rules {
				fmt.Println(r)
			}
		},
	}
	list.Flags().BoolVar(&asJSON, "json", false, "Machine-readable output")

	for _, c := range []*cobra.Command{show, open, closeCmd} {
		c.Flags().StringSliceVar(&subnets, "subnet", nil,
			"Source subnet(s) allowed in, e.g. 10.0.0.0/24 (default: this host's subnet)")
		c.Flags().BoolVar(&allowAny, "allow-any", false,
			"Open to any source. Unsafe unless this host is already behind a firewall.")
		c.Flags().BoolVar(&metrics, "metrics", false,
			"Also open the metrics port")
	}

	cmd.AddCommand(show, open, closeCmd, list)
	return cmd
}

// scopeFrom resolves the source scope, defaulting to this host's own subnet.
//
// The default is computed rather than "any" on purpose: the operator who runs the command usually
// cannot be trusted to notice that an unscoped rule on an unauthenticated port is a remote shell.
func scopeFrom(subnets []string, allowAny bool, cfg *config.Config) (onboard.Scope, error) {
	if allowAny {
		return onboard.Scope{AllowAny: true}, nil
	}
	if len(subnets) > 0 {
		return onboard.Scope{Subnets: subnets}, nil
	}
	scope, err := onboard.DefaultScope()
	if err != nil {
		return onboard.Scope{}, fmt.Errorf("cannot work out this host's subnet (%v); "+
			"pass --subnet 10.0.0.0/24 or --allow-any", err)
	}
	// The masters must be admitted whatever subnet they live on, since that is the traffic the rule
	// exists to allow.
	for _, m := range onboard.MasterHosts(cfg) {
		if host := onboard.HostOnly(m); host != "" {
			scope.Subnets = append(scope.Subnets, host)
		}
	}
	return scope, nil
}

func printFirewallPlan(p onboard.FirewallPlan) {
	fmt.Printf("Inbound rules for this node, scoped to: %s\n\n", p.Scope)
	for _, r := range p.Rules {
		fmt.Printf("  %-28s %s/%d\n", r.DisplayName, r.Protocol, r.Port)
	}
	if cmds := p.Commands(); len(cmds) > 0 {
		fmt.Println("\nCommands:")
		for _, c := range cmds {
			fmt.Printf("  %s\n", c)
		}
	}
}
