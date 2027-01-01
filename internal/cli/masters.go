package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"text/tabwriter"
	"time"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/export"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/internal/version"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/spf13/cobra"
)

// exportLockTimeout is long enough for a master that is just exiting to close its files.
const exportLockTimeout = 2 * time.Second

// MastersCmd works on the masters themselves rather than through them.
func MastersCmd(cfgLoader func() *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "masters",
		Short: "Maintain the masters of a cluster",
	}
	cmd.AddCommand(mastersExportCmd(cfgLoader))
	return cmd
}

func mastersExportCmd(cfgLoader func() *config.Config) *cobra.Command {
	var opts export.Options
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Write the state of this stopped master to a file",
		Long: `Write the state of this stopped master to one file, which a later version can import.

Run it on the master, as the account that owns its data. The master must be stopped, and its data
is not changed. The file contains the environment variables of every job, which may be secrets.

In a cluster, stop all masters, export each of them and keep the file with the highest term; if
several share that term, the one among them with the highest index.

Examples:
  tasch masters export --output /backup/tasch.state
  tasch masters export --output /backup/tasch.state --force`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true // From here on, an error is not about how it was called.
			cfg := cfgLoader()
			opts.StorePath = config.StorePath()
			opts.TaschVersion = version.Version
			opts.LockTimeout = exportLockTimeout
			if cfg.HA.Enabled {
				opts.Cluster = &export.Cluster{
					NodeID: cfg.HA.NodeID, DataDir: cfg.HA.DataDir,
					MaxQueueSize: cfg.MaxQueueSize, Weights: fairshareWeights(cfg),
				}
			}

			// Interrupting must remove the unfinished file, since it holds secrets too.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			res, err := export.Run(ctx, opts)
			if err != nil {
				return explainExport(err)
			}
			printExport(cmd.OutOrStdout(), cmd.ErrOrStderr(), opts, res)
			return nil
		},
	}
	cmd.Flags().StringVarP(&opts.Output, "output", "o", "", "File to write (required)")
	cmd.Flags().BoolVar(&opts.Force, "force", false, "Replace the file if it exists")
	cmd.Flags().BoolVar(&opts.SkipUnreadable, "skip-unreadable", false,
		"Leave out records of tasch.db that cannot be read, and list them")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

// fairshareWeights are the weights StartMaster gives the scheduler.
func fairshareWeights(cfg *config.Config) scheduler.FairshareWeights {
	if !cfg.Fairshare.Enabled {
		return scheduler.FairshareWeights{}
	}
	return scheduler.FairshareWeights{
		PerCPUSecond:    cfg.Fairshare.CPUSecondWeight,
		PerGPUSecond:    cfg.Fairshare.GPUSecondWeight,
		PerGBHourMemory: cfg.Fairshare.GBHourMemWeight,
	}
}

// explainExport adds what to do about the errors an operator is likely to meet.
func explainExport(err error) error {
	switch {
	case errors.Is(err, store.ErrInUse):
		return fmt.Errorf("%w\nStop it first, with 'tasch stop' or through its service", err)
	case errors.Is(err, export.ErrUnreadable):
		return fmt.Errorf("%w\nNothing was written. --skip-unreadable leaves such records out and lists them", err)
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w\nRun this on a master, with the same --config and account it runs with", err)
	}
	return err
}

func printExport(out, errOut io.Writer, opts export.Options, res *export.Result) {
	src := res.Header.Source
	_, _ = fmt.Fprintf(out, "Exported to %s\n\n", opts.Output)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if src.Kind == export.SourceRaft {
		_, _ = fmt.Fprintf(w, "source\tmaster %s of a cluster (%s)\n", src.NodeID, opts.Cluster.DataDir)
		_, _ = fmt.Fprintf(w, "last entry\tterm %d, index %d\n", src.LastTerm, src.LastIndex)
		if src.SnapshotIndex > 0 {
			_, _ = fmt.Fprintf(w, "snapshot\tterm %d, index %d\n", src.SnapshotTerm, src.SnapshotIndex)
		}
		if res.Refused > 0 {
			_, _ = fmt.Fprintf(w, "refused\t%d command(s) in the log, as in the running cluster\n", res.Refused)
		}
	} else {
		_, _ = fmt.Fprintf(w, "source\tsingle master (%s)\n", opts.StorePath)
	}
	for _, kind := range export.Kinds {
		if n := res.Counts[kind]; n > 0 {
			_, _ = fmt.Fprintf(w, "%s \t%d\n", kind, n)
		}
	}
	_ = w.Flush()

	if src.Kind == export.SourceRaft {
		_, _ = fmt.Fprintf(out, `
Compare the last entry with the other masters and keep the export with the highest term, then the
highest index. Among a majority of the masters, that one holds every change the cluster agreed on.
The disk does not record which entries were agreed on. The %d applied from the log may include a few
that were not; a new leader would have kept them as well.
Dead letters, history and user environments come from this master only.
`, src.LastIndex-src.SnapshotIndex)
	}

	for _, s := range res.Skipped {
		_, _ = fmt.Fprintf(errOut, "Skipped: %q in %s: %s\n", s.Key, s.Bucket, s.Error)
	}
	for _, warning := range res.Warnings {
		_, _ = fmt.Fprintf(errOut, "Warning: %s\n", warning)
	}
	if res.Workspaces > 0 {
		_, _ = fmt.Fprintf(errOut, "Warning: %d workspace(s) were left out; they belong to this machine\n", res.Workspaces)
	}
	_, _ = fmt.Fprintln(errOut, "Warning: the file contains job environment variables and output, which may be "+
		"secrets. Keep it private and delete it after the import.")
}
