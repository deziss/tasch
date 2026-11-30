package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/onboard"
	"github.com/spf13/cobra"
)

// doctorCmd diagnoses why this node cannot reach or join its cluster.
//
// The reason it exists is that the same log line covers four unrelated faults in a mixed-OS fleet,
// and each one is fixed on a different machine with a different command. The checks are ordered so the
// cheapest and most likely explanation is answered first, and each hint names the machine to act on.
func doctorCmd(loadCfg func() *config.Config) *cobra.Command {
	var (
		master   string
		asJSON   bool
		skipTime bool
	)

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check whether this node can reach its cluster",
		Long: `Check whether this node can reach the cluster it is configured for.

Runs, in order: hostname resolution, the master's gRPC port, the gossip port, TLS, and this machine's
time synchronisation. Each failure says which machine to fix and what to run there.

It exits non-zero when a check fails, and the codes are distinct per cause so a deployment script can
branch on the reason:

  0 ok or warnings   1 configuration problem   2 port blocked
  3 DNS              4 gossip/UDP              5 TLS

Examples:
  tasch doctor
  tasch doctor --master master01.corp.example.com
  tasch doctor --master 10.0.0.5:50051   # also overrides the port
  tasch doctor --json > before.json`,
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadCfg()

			targets := []string{master}
			if master == "" {
				targets = onboard.MasterHosts(cfg)
			}
			if len(targets) == 0 {
				fmt.Println("No master is configured. Run `tasch setup` first.")
				os.Exit(1)
			}

			report := &onboard.Report{}
			for _, addr := range targets {
				if len(targets) > 1 {
					report.Add(onboard.Result{
						Name:   "master",
						Status: onboard.StatusOK,
						Detail: addr,
					})
				}
				r := onboard.Run(onboard.TargetFromConfig(cfg, addr))
				if len(targets) > 1 {
					// Label each result with the master it belongs to: one of several masters being
					// unreachable is a different problem than all of them being unreachable.
					host := onboard.HostOnly(addr)
					for i := range r.Results {
						r.Results[i].Target = host
					}
				}
				report.Results = append(report.Results, r.Results...)
			}
			if skipTime {
				report.Results = dropChecksNamed(report.Results, "Time sync")
			}

			if asJSON {
				// The exit code goes in the payload as well as the process status, so a script that
				// captures stdout does not have to also inspect the exit status to branch.
				payload := struct {
					Results  []onboard.Result `json:"results"`
					ExitCode int              `json:"exit_code"`
					Healthy  bool             `json:"healthy"`
				}{report.Results, report.ExitCode(), !report.Failed()}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(payload); err != nil {
					fmt.Printf("cannot write JSON: %v\n", err)
					os.Exit(1)
				}
				os.Exit(payload.ExitCode)
			}

			fmt.Print(report.String())
			printSummary(report)

			// A failing check exits non-zero on its own. A command whose whole purpose is to answer
			// "can this node join?" must not report success while saying it cannot; the distinct codes
			// let a deployment script branch on the cause.
			if report.Failed() {
				os.Exit(report.ExitCode())
			}
		},
	}

	cmd.Flags().StringVar(&master, "master", "",
		"Check this master instead of the configured ones (host, or host:port to override the port)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Machine-readable output")
	cmd.Flags().BoolVar(&skipTime, "skip-time", false, "Do not check time synchronisation")

	return cmd
}

// printSummary turns the results into a single next action, because an operator scanning a wall of
// checks wants the one thing to do.
func printSummary(report *onboard.Report) {
	fails := 0
	warns := 0
	for _, r := range report.Results {
		switch r.Status {
		case onboard.StatusFail:
			fails++
		case onboard.StatusWarn:
			warns++
		}
	}
	fmt.Println()
	switch {
	case fails > 0:
		fmt.Printf("%d problem(s) prevent this node from joining. Fix the first one and re-run.\n", fails)
		if onboard.FirewallSupported() {
			fmt.Println("To open this machine's ports once the master's side is correct: tasch firewall open")
		}
	case warns > 0:
		fmt.Printf("This node can reach the cluster. %d warning(s) above are worth fixing.\n", warns)
	default:
		fmt.Println("This node can reach the cluster. Start it with: tasch start")
	}
}

// dropChecksNamed removes results whose check name starts with prefix, for --skip-time.
func dropChecksNamed(results []onboard.Result, prefix string) []onboard.Result {
	out := make([]onboard.Result, 0, len(results))
	for _, r := range results {
		if strings.HasPrefix(r.Name, prefix) {
			continue
		}
		out = append(out, r)
	}
	return out
}
