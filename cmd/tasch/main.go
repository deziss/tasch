package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/deziss/tasch/internal/cli"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/daemon"
	"github.com/deziss/tasch/internal/secret"
	"github.com/deziss/tasch/internal/setup"
	"github.com/deziss/tasch/internal/version"
	"github.com/spf13/cobra"
)

var configPath string

func main() {
	// Teach the config loader about the secret store before anything can read a config, so a
	// client_token written as a reference resolves for every subcommand.
	secret.Install()

	rootCmd := &cobra.Command{
		Use:   "tasch",
		Short: "Tasch — Distributed Task Scheduler",
		Long: `Tasch is a lightweight, distributed task scheduler with GPU support.

Get started:
  tasch setup     Interactive setup wizard
  tasch start     Start the scheduler
  tasch nodes     View cluster nodes
  tasch jobs      Manage jobs`,
		Version: version.String(),
	}
	// Print the full build description rather than just the number, so a deployed node can be
	// matched to a commit.
	rootCmd.SetVersionTemplate("{{.Version}}\n")

	rootCmd.PersistentFlags().StringVar(&configPath, "config", config.DefaultPath(), "Config file path")

	rootCmd.AddCommand(setupCmd())
	rootCmd.AddCommand(startCmd())
	rootCmd.AddCommand(stopCmd())
	rootCmd.AddCommand(serviceCmd(loadConfig))
	rootCmd.AddCommand(cli.NodesCmd(loadConfig))
	rootCmd.AddCommand(cli.JobsCmd(loadConfig))
	rootCmd.AddCommand(cli.ReserveCmd(loadConfig))
	rootCmd.AddCommand(cli.WorkspaceCmd(loadConfig))
	rootCmd.AddCommand(clusterCmd(loadConfig))
	rootCmd.AddCommand(cli.MastersCmd(loadConfig))
	rootCmd.AddCommand(doctorCmd(loadConfig))
	rootCmd.AddCommand(firewallCmd(loadConfig))
	rootCmd.AddCommand(tokenCmd())
	rootCmd.AddCommand(versionCmd())
	rootCmd.AddCommand(configCmd())
	rootCmd.AddCommand(sandboxInitCmd())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

// readConfig loads the config at path, or the defaults when there is no such file. found says
// which. Any other failure is an error: falling back to the defaults for a file that exists but
// does not load would replace the operator's settings with ones that have authentication off.
func readConfig(path string) (cfg *config.Config, found bool, err error) {
	cfg, err = config.LoadConfig(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		cfg = config.DefaultConfig()
	case err != nil:
		return nil, false, err
	default:
		found = true
	}
	if err := cfg.ApplyEnvOverrides(); err != nil {
		return nil, found, fmt.Errorf("invalid environment override: %w", err)
	}
	return cfg, found, nil
}

func loadConfig() *config.Config {
	cfg, _, err := readConfig(configPath)
	if err != nil {
		log.Fatalf("%v", err)
	}
	return cfg
}

// loadConfigForStop is loadConfig for commands that must work on a node whose config has since
// been broken. They need the file only for the drain timeout, and refusing to stop a running node
// because of a typo would leave the operator to kill it, losing the drain altogether.
func loadConfigForStop() *config.Config {
	cfg, _, err := readConfig(configPath)
	if err != nil {
		cfg = config.DefaultConfig()
		log.Printf("Warning: %v; using the default drain timeout of %ds", err, cfg.DrainTimeout)
	}
	return cfg
}

// --- setup ---

func setupCmd() *cobra.Command {
	var nonInteractive bool
	var role, nodeName, masterAddr string
	var gossipPort, grpcPort, zmqPort int

	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Configure this node (interactive wizard)",
		Run: func(cmd *cobra.Command, args []string) {
			var cfg *config.Config
			var err error

			if nonInteractive {
				cfg, err = setup.RunNonInteractive(role, nodeName, masterAddr, gossipPort, grpcPort)
			} else {
				cfg, err = setup.RunInteractive()
			}
			if err != nil {
				log.Fatalf("Setup failed: %v", err)
			}

			if err := config.SaveConfig(configPath, cfg); err != nil {
				log.Fatalf("Failed to write config: %v", err)
			}

			fmt.Printf("\nConfig written to %s\n", configPath)
			// Not just "start with tasch start": on Windows that command leaves the node blocked by
			// the firewall and dead at logoff, which is the failure operators actually hit.
			fmt.Print(setup.NextSteps(cfg))
		},
	}

	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "Skip interactive prompts")
	cmd.Flags().StringVar(&role, "role", "", "Node role: master, worker, both")
	cmd.Flags().StringVar(&nodeName, "node-name", "", "Node name")
	cmd.Flags().StringVar(&masterAddr, "master-addr", "", "Master address")
	cmd.Flags().IntVar(&gossipPort, "gossip-port", 0, "Gossip port")
	cmd.Flags().IntVar(&grpcPort, "grpc-port", 0, "gRPC port")
	// Accepted so that existing provisioning scripts keep working.
	cmd.Flags().IntVar(&zmqPort, "zmq-port", 0, "")
	_ = cmd.Flags().MarkDeprecated("zmq-port", "nothing listens on it any more")

	return cmd
}

// --- start ---

func startCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start tasch (master/worker/both based on config)",
		Long: "Start a tasch node in the foreground.\n\n" +
			"Stops gracefully on Ctrl+C (SIGINT/SIGTERM), letting running jobs finish within\n" +
			"drain_timeout. When started by a service manager, which offers no console to signal,\n" +
			"the node hands its lifecycle over to the service manager instead.",
		Run: func(cmd *cobra.Command, args []string) {
			cfg, found, err := readConfig(configPath)
			if err != nil {
				log.Fatalf("%v", err)
			}
			if !found {
				fmt.Println("No config found. Run 'tasch setup' first.")
				os.Exit(1)
			}

			// A service has no console, so its log has to go to a file. Installed before anything
			// starts, so every daemon event - including memberlist's and gRPC's, which use the
			// standard log package - lands in one parseable stream.
			logDest := setupLogging(cfg)

			// Checked before the service branch, so a service refuses the same configs a
			// foreground start does. The log file is already open, so the reason is recorded.
			if err := cfg.Validate(); err != nil {
				log.Fatalf("Invalid configuration: %v", err)
			}

			// Started by the service control manager: from here the SCM drives start and stop.
			if daemon.RunningAsService() {
				if err := daemon.RunService(daemon.ServiceName(), newServiceNode(cfg),
					time.Duration(cfg.DrainTimeout)*time.Second); err != nil {
					log.Fatalf("Service: %v", err)
				}
				return
			}

			// Double-start prevention. Check that the PID is actually alive rather than trusting
			// the file's existence - a stale file from a crash would otherwise block every
			// subsequent start, and the supervisor would restart-loop into a failed unit.
			if pid, running := daemon.IsRunning(); running {
				fmt.Printf("Tasch is already running (PID %d). Stop with: tasch stop\n", pid)
				os.Exit(1)
			} else if pid != 0 {
				fmt.Printf("Removing stale PID file for dead process %d.\n", pid)
				daemon.RemovePID()
			}

			n, err := boot(cfg)
			if err != nil {
				log.Fatalf("%v", err)
			}
			if logDest != "" {
				n.printf("  Log: %s", logDest)
			}
			n.printf("Tasch is running. Stop with: tasch stop")

			sigChan := make(chan os.Signal, 1)
			signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
			sig := <-sigChan
			n.printf("Received %v, shutting down...", sig)

			n.drain(time.Duration(cfg.DrainTimeout) * time.Second)
			n.printf("Tasch stopped.")
		},
	}
}

// --- stop ---

func stopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the running tasch instance",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadConfigForStop()
			// Outlast the daemon's own drain, plus a margin for the final shutdown steps.
			if err := daemon.StopDaemon(cfg.DrainTimeout + 15); err != nil {
				log.Fatalf("%v", err)
			}
		},
	}
}

// --- sandbox-init ---

// sandboxInitCmd is how the worker re-enters this binary inside a job's new namespaces. It is
// hidden because it is not a user-facing command: it reads its plan from the environment the
// worker set, and does nothing useful anywhere else.
func sandboxInitCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "sandbox-init",
		Hidden: true,
		Short:  "Internal: run a job inside its sandbox",
		Run: func(cmd *cobra.Command, args []string) {
			daemon.SandboxInit()
		},
	}
}

// --- version ---

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the build version, commit, and toolchain",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println(version.String())
		},
	}
}

// --- config ---

func configCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect and check the configuration",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "validate",
		Short: "Check the config for errors without starting anything",
		Run: func(cmd *cobra.Command, args []string) {
			cfg, err := config.LoadConfig(configPath)
			if err != nil {
				fmt.Printf("Config error: %v\n", err)
				os.Exit(1)
			}
			if err := cfg.ApplyEnvOverrides(); err != nil {
				fmt.Printf("Environment override error: %v\n", err)
				os.Exit(1)
			}
			if err := cfg.Validate(); err != nil {
				fmt.Printf("Invalid configuration: %v\n", err)
				os.Exit(1)
			}

			fmt.Printf("Config %s is valid.\n", configPath)
			fmt.Printf("  role:    %s\n", cfg.Role)
			fmt.Printf("  node:    %s\n", cfg.NodeName)
			fmt.Printf("  master:  %s\n", cfg.GRPCAddr())

			// Call out the settings that silently leave a cluster wide open.
			if !cfg.Auth.Enabled {
				fmt.Println("  WARNING: auth.enabled is false — any host that can reach the gRPC port")
				fmt.Println("           can run arbitrary commands on every worker.")
			}
			if cfg.Gossip.EncryptionKey == "" && cfg.Gossip.KeyFile == "" {
				fmt.Println("  WARNING: gossip.encryption_key is unset — any host can join the cluster")
				fmt.Println("           and advertise fabricated resources to attract jobs.")
			}
			if !cfg.TLS.Enabled {
				fmt.Println("  WARNING: tls.enabled is false — job commands and environment variables")
				fmt.Println("           travel in cleartext.")
			}
			if cfg.MaxConcurrentJobs == 0 {
				fmt.Println("  NOTE:    max_concurrent_jobs is unlimited; a burst of submissions can")
				fmt.Println("           fork a worker to death.")
			}
		},
	})
	return cmd
}

// --- cluster ---

func clusterCmd(cfgLoader func() *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Inspect the master cluster",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show which master is the leader",
		Run: func(cmd *cobra.Command, args []string) {
			cli.ClusterStatus(cfgLoader())
		},
	})
	return cmd
}
