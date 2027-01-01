package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/spf13/cobra"
)

// cancelBatch is the most jobs the master accepts in one request.
const cancelBatch = 1000

// cancelJobsCmd builds `tasch jobs cancel`.
func cancelJobsCmd(cfgLoader func() *config.Config) *cobra.Command {
	var array, group string
	cmd := &cobra.Command{
		Use:   "cancel [job_id]...",
		Short: "Cancel queued or running jobs",
		Long: "Cancel queued or running jobs, every unfinished task of an array (--array), or every\n" +
			"rank of a distributed job (--group). Jobs that have already finished are left as they are.",
		Example: "  tasch jobs cancel 3f2a91c04be7d865\n" +
			"  tasch jobs cancel --array 9be01c77a2d34f10",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			if err := cancelJobs(context.Background(), client, os.Stdout, args, array, group); err != nil {
				log.Fatalf("Cancel failed: %v", err)
			}
		},
	}
	cmd.Flags().StringVar(&array, "array", "", "Cancel every unfinished task of this array")
	cmd.Flags().StringVar(&group, "group", "", "Cancel every rank of this distributed job")
	return cmd
}

func cancelJobs(ctx context.Context, client pb.SchedulerServiceClient, out io.Writer, ids []string, array, group string) error {
	var requests []*pb.CancelJobsRequest
	switch {
	case len(ids) == 1 && array == "" && group == "":
		// The older call, so that this works with an older master too.
		resp, err := client.CancelJob(ctx, &pb.CancelJobRequest{JobId: ids[0]})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "Job %s: %s — %s\n", resp.JobId, resp.Status, resp.Message)
		return nil
	case len(ids) > 0 && array == "" && group == "":
		for batch := range slices.Chunk(ids, cancelBatch) {
			requests = append(requests, &pb.CancelJobsRequest{JobIds: batch})
		}
	case len(ids) == 0 && (array == "") != (group == ""):
		requests = append(requests, &pb.CancelJobsRequest{ArrayId: array, GroupId: group})
	default:
		return errors.New("give either job IDs, --array or --group")
	}

	var cancelled, finished, failed int32
	var err error
	for _, req := range requests {
		var resp *pb.CancelJobsResponse
		if resp, err = client.CancelJobs(ctx, req); err != nil {
			break // after printing what the batches before it did
		}
		cancelled += resp.Cancelled
		finished += resp.AlreadyFinished
		failed += resp.Failed
		for _, f := range resp.Failures {
			_, _ = fmt.Fprintf(out, "%s: %s\n", f.JobId, f.Message)
		}
	}
	if err == nil || cancelled+finished+failed > 0 {
		_, _ = fmt.Fprintf(out, "%d cancelled, %d already finished, %d failed\n", cancelled, finished, failed)
	}
	if err == nil && failed > 0 {
		err = fmt.Errorf("%d job%s could not be cancelled", failed, plural(int(failed)))
	}
	return err
}
