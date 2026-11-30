package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/secret"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// tokenCmd manages the credential this node presents to its master.
//
// It exists because the token previously had exactly one home - plaintext in config.yaml - and on a
// shared Windows PC that is a credential leak. Storing it here keeps the config file holding only a
// reference, so the token stops traveling in config backups, `tasch config` dumps, and the YAML an
// operator pastes into a support ticket.
func tokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Manage the credential this node sends to its master",
		Long: `Manage the credential this node sends to its master.

The token is stored outside config.yaml, in this machine's state directory, protected by the operating
system where that is possible. config.yaml keeps a reference such as ` + "`client_token: dpapi:master01`" + `.

On Windows the value is encrypted with DPAPI and opens only for the Windows account that stored it. If
the node runs as a service under a different account, set TASCH_AUTH_TOKEN in that account's
environment instead, or store the token again from the account that runs the service.`,
	}

	cmd.AddCommand(tokenSetCmd(), tokenStatusCmd(), tokenClearCmd())

	return cmd
}

func tokenSetCmd() *cobra.Command {
	var (
		name  string
		value string
	)

	cmd := &cobra.Command{
		Use:   "set",
		Short: "Store the master's access token",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadConfig()

			if name == "" {
				name = secret.NameForAddress(cfg.GRPCAddrs())
			}

			if value == "" {
				entered, err := promptHidden("Token: ")
				if err != nil {
					fmt.Printf("Cannot read the token: %v\n"+
						"Pass it with --token or set TASCH_AUTH_TOKEN instead.\n", err)
					os.Exit(1)
				}
				value = entered
			}

			if value == "" {
				fmt.Println("The token is empty; nothing was stored.")
				os.Exit(1)
			}

			ref, err := secret.Store(name, value)
			if err != nil {
				fmt.Printf("Cannot store the token: %v\n", err)
				os.Exit(1)
			}

			// Write the reference, not the value, into the config. Do it as a read-modify-write of
			// the live config so the rest of the operator's settings survive.
			cfg.ClientToken = ref
			if err := config.SaveConfig(configPath, cfg); err != nil {
				fmt.Printf("Token stored, but config.yaml could not be updated: %v\n"+
					"Set it by hand: client_token: %s\n", err, ref)
				os.Exit(1)
			}

			fmt.Printf("Token stored for %s.\n", name)
			fmt.Printf("config.yaml now holds the reference: client_token: %s\n", ref)
			fmt.Printf("Location: %s\n", secret.Locate(name))
		},
	}

	cmd.Flags().StringVar(&name, "name", "",
		"What to call this token (default: the master's host)")
	cmd.Flags().StringVar(&value, "token", "",
		"The token itself. Omit it to be prompted - passing it on the command line leaves it in shell history")

	return cmd
}

func tokenStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show how this node's token is stored (never the value)",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			cfg, err := config.LoadConfig(configPath)
			if err != nil {
				// LoadConfig resolves references, so a failure here usually means the stored value
				// cannot be opened on this machine - which is precisely what status should report.
				if errors.Is(err, secret.ErrNotFound) || strings.Contains(err.Error(), "decrypt") {
					fmt.Printf("Config points at a stored token that this machine cannot open:\n  %v\n", err)
					os.Exit(1)
				}
				fmt.Printf("Cannot read the config: %v\n", err)
				os.Exit(1)
			}

			source, ref := cfg.TokenStorage()
			// loadConfig applies TASCH_AUTH_TOKEN last, so a token from the environment looks like a
			// plaintext one and would be misreported as living in the config file.
			if os.Getenv("TASCH_AUTH_TOKEN") != "" {
				fmt.Printf("Token: set, %d characters, from TASCH_AUTH_TOKEN.\n", len(cfg.ClientToken))

				return
			}

			switch source {
			case config.TokenUnresolved:
				// Only reachable if the store was unavailable at load time.
				fmt.Printf("Token: %s (%s), and the secret store could not be read.\n", source, ref)
			case config.TokenNone:
				fmt.Println("Token: not set")
				if cfg.Auth.Enabled {
					fmt.Println("This cluster requires a token. Run `tasch token set`.")
				}
			case config.TokenStore:
				fmt.Printf("Token: set, %d characters, %s.\n", len(cfg.ClientToken), source)
				fmt.Printf("Reference: %s\n", ref)
			default:
				fmt.Printf("Token: set, %d characters, %s.\n", len(cfg.ClientToken), source)
				fmt.Println("Move it out of the config file with `tasch token set`.")
			}
		},
	}
}

func tokenClearCmd() *cobra.Command {
	var name string

	cmd := &cobra.Command{
		Use:   "clear",
		Short: "Delete a stored token",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			cfg := loadConfig()
			if name == "" {
				name = secret.NameForAddress(cfg.GRPCAddrs())
			}
			if err := secret.Delete(name); err != nil {
				fmt.Printf("Cannot delete the stored token: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("Deleted the stored token %q. If config.yaml still references it, run `tasch token set`.\n", name)
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Which token to delete (default: the master's host)")

	return cmd
}

// promptHidden reads a secret without echoing it, and without leaving it in shell history.
//
// The setup wizard used to read the token with ReadString, which echoed every character to the console
// - in front of anyone standing at the machine, and into any screen recording of the install.
func promptHidden(label string) (string, error) {
	fd := int(os.Stdin.Fd())

	if term.IsTerminal(fd) {
		fmt.Print(label)

		b, err := term.ReadPassword(fd)
		fmt.Println()
		if err != nil {
			return "", err
		}

		return strings.TrimSpace(string(b)), nil
	}

	// Not a terminal: the token is being piped in, which is how a provisioning script supplies it.
	// term.ReadPassword on a pipe would read to EOF and swallow the rest of the script's input.
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}

	return strings.TrimSpace(line), nil
}
