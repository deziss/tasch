package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/daemon"
	"github.com/spf13/cobra"
)

// serviceCmd manages Tasch as a supervised service.
//
// Before this, the only way to run Tasch at boot was to write the unit or `sc.exe create` invocation
// by hand, and the hand-written Windows version reliably omitted the two settings that matter on a
// server: a stop timeout longer than the drain, and recovery actions after a crash. The subcommands
// are the same on every platform even though only Windows and Linux implement them, so a runbook
// written for one does not fail confusingly on the other.
func serviceCmd(loadCfg func() *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Install and control Tasch as a system service",
		Long: `Manage Tasch as a service that starts at boot and restarts if it fails.

On Windows this registers with the service control manager, gives the service a stop timeout long
enough to drain running jobs, and sets crash recovery actions. On Linux it installs the hardened
systemd unit shipped with Tasch, which is what delegates the cpu, memory and pids controllers so
jobs are actually confined.`,
	}

	var account, password, displayName, description string
	var force bool

	install := &cobra.Command{
		Use:   "install",
		Short: "Register Tasch as a service",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadCfg()
			if err := cfg.Validate(); err != nil {
				log.Fatalf("Invalid configuration: %v", err)
			}

			// The service must be told which config to read: the SCM starts the binary with no
			// working directory guarantee, so a relative default would resolve somewhere unexpected.
			exeArgs := []string{"start", "--config", absOrDie(configPath)}

			opts := daemon.ServiceOptions{
				Name:        daemon.ServiceName(),
				DisplayName: displayName,
				Description: description,
				Account:     account,
				Password:    password,
				Arguments:   exeArgs,
				Force:       force,
			}
			if err := daemon.InstallService(opts, cfg.DrainTimeout); err != nil {
				log.Fatalf("%v", err)
			}
		},
	}
	install.Flags().StringVar(&account, "account", "", `service account (Windows only; "" = LocalSystem)`)
	install.Flags().StringVar(&password, "password", "", "password for --account (Windows only)")
	install.Flags().StringVar(&displayName, "display-name", "", "name shown in services.msc")
	install.Flags().StringVar(&description, "description", "", "description shown in services.msc")
	install.Flags().BoolVar(&force, "force", false, "replace an existing unit file (Linux)")

	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the service registration",
		Long: `Remove the service registration.

Files under the state directory are deliberately kept: removing the service should not silently
delete job history or the replicated log.`,
		Run: func(cmd *cobra.Command, args []string) {
			keepEventLog, _ := cmd.Flags().GetBool("keep-event-log")
			if err := daemon.UninstallService(daemon.ServiceName(), !keepEventLog); err != nil {
				log.Fatalf("%v", err)
			}
		},
	}
	uninstall.Flags().Bool("keep-event-log", false, "keep the Windows event log source registered")

	start := &cobra.Command{
		Use:   "start",
		Short: "Start the service",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadCfg()
			if err := daemon.StartService(daemon.ServiceName(), serviceWaitSeconds(cfg)); err != nil {
				log.Fatalf("%v", err)
			}
		},
	}

	stop := &cobra.Command{
		Use:   "stop",
		Short: "Stop the service, letting running jobs finish",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadConfigForStop()
			if err := daemon.StopService(daemon.ServiceName(), serviceWaitSeconds(cfg)); err != nil {
				log.Fatalf("%v", err)
			}
		},
	}

	var asJSON bool
	status := &cobra.Command{
		Use:   "status",
		Short: "Show the service state and where its log is",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadCfg()
			state, pid, err := daemon.ServiceState(daemon.ServiceName())
			if err != nil {
				if asJSON {
					fmt.Printf("{\"installed\": false, \"error\": %q}\n", err.Error())
					return
				}
				fmt.Printf("%v\n", err)
				if !daemon.ServiceSupported() {
					fmt.Println("This platform has no service integration; `tasch start` under your own supervisor " +
						"is the supported way to run it.")
				}
				os.Exit(1)
			}
			logDest := daemon.ServiceLogFile(cfg)
			if asJSON {
				fmt.Printf("{\"installed\": true, \"state\": %q, \"pid\": %d, \"log\": %q}\n", state, pid, logDest)
				return
			}
			fmt.Printf("Service %q: %s\n", daemon.ServiceName(), state)
			if pid != 0 {
				fmt.Printf("  pid: %d\n", pid)
			}
			fmt.Printf("  log: %s\n", logDest)
			if dir, err := config.StateDir(); err == nil {
				fmt.Printf("  state: %s\n", dir)
			}
			// The stop timeout is baked in at install time, so raising drain_timeout later silently
			// leaves the node at risk of being killed mid-drain. Say so rather than leaving it hidden.
			if stop := daemon.ServiceStopTimeout(daemon.ServiceName()); stop > 0 {
				drain := time.Duration(cfg.DrainTimeout) * time.Second
				fmt.Printf("  stop timeout: %s\n", stop.Round(time.Second))
				if stop < drain+30*time.Second {
					fmt.Printf("  warning: the drain is allowed %s but the service manager waits only %s.\n"+
						"       Running jobs can be killed early. Re-run `tasch service install` to raise it.\n",
						drain, stop.Round(time.Second))
				}
			}
		},
	}
	status.Flags().BoolVar(&asJSON, "json", false, "machine-readable output")

	cmd.AddCommand(install, uninstall, start, stop, status)
	return cmd
}

// serviceWaitSeconds is how long the CLI waits for a service action, sized from the drain so the CLI
// never gives up before the service manager has finished its own graceful stop.
func serviceWaitSeconds(cfg *config.Config) int {
	return cfg.DrainTimeout + 45
}

func absOrDie(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		log.Fatalf("Cannot resolve the config path %q: %v", path, err)
	}
	return abs
}
