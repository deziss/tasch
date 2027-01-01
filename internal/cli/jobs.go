package cli

import (
	"context"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/store"
	"github.com/spf13/cobra"
)

func parseEnvFlags(envFlags []string) map[string]string {
	result := make(map[string]string)
	for _, e := range envFlags {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			result[parts[0]] = parts[1]
		}
	}
	return result
}

// defaultListLimit bounds what a bare `tasch jobs` prints. A busy cluster holds far more jobs
// than anyone wants scrolling past; the count of what was omitted is shown at the end.
const defaultListLimit = 200

// jobsLimit is set by the --limit flag.
var jobsLimit = defaultListLimit

// JobsCmd returns the `tasch jobs` command tree.
func JobsCmd(cfgLoader func() *config.Config) *cobra.Command {
	var listStateFilter string

	jobsCmd := &cobra.Command{
		Use:   "jobs",
		Short: "Manage cluster jobs (list, submit, train, cancel, status, logs)",
		Run: func(cmd *cobra.Command, args []string) {
			// Bare `tasch jobs` = list all
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()
			listJobs(client, listStateFilter)
		},
	}
	jobsCmd.Flags().StringVarP(&listStateFilter, "state", "s", "", "Filter by state (QUEUED, RUNNING, COMPLETED, FAILED, CANCELLED)")
	jobsCmd.Flags().IntVar(&jobsLimit, "limit", defaultListLimit, "Maximum jobs to show; 0 for all")

	// --- submit ---
	var submitPriority int32
	var submitUser string
	var submitWalltime int32
	var submitGPUs int32
	var submitCPUs int32
	var submitMemoryMB int32
	var submitEnvVars []string
	var submitDependsOn []string
	var submitDependencyMode string
	var submitArray string
	var submitPartition string
	var submitAccount string
	var submitOS, submitArch, submitPlatform string

	submitCmd := &cobra.Command{
		Use:   "submit [cel_expression] [command]",
		Short: "Submit a new job to the cluster",
		Long: `Submit a new job to the cluster.

With two arguments the first is a CEL requirement over the node's ClassAd and the second the command:

  tasch jobs submit "ad.gpu_count >= 2" "python train.py"

With one argument it is the command, and any constraint comes from --os, --arch or --platform:

  tasch jobs submit --platform windows/amd64 "report.bat"

Passing the requirement as "" with the command in the second position still works, and is what
scripts written before the placement flags use.`,
		Args: cobra.RangeArgs(1, 2),
		Run: func(cmd *cobra.Command, args []string) {
			// Which argument is the command depends on how many were given, so a one-argument
			// submission cannot be read as a requirement with no command - the mistake the empty
			// quoted argument existed to avoid.
			expr, command := "true", args[0]
			if len(args) == 2 {
				expr, command = args[0], args[1]
			}

			requirement, err := composeRequirement(expr, submitOS, submitArch, submitPlatform)
			if err != nil {
				log.Fatalf("%v", err)
			}
			// No positional expression and no placement flags means the job may run anywhere. The
			// master rejects an empty requirement, because an empty CEL string is more often a shell
			// quoting mistake than an intentional "anything".
			if requirement == "" {
				requirement = "true"
			}

			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			resp, err := client.SubmitJob(context.Background(), &pb.SubmitJobRequest{
				CelRequirement:   requirement,
				Command:          command,
				Priority:         submitPriority,
				User:             submitUser,
				WalltimeSeconds:  submitWalltime,
				GpusRequired:     submitGPUs,
				CpusRequired:     submitCPUs,
				MemoryRequiredMb: submitMemoryMB,
				EnvVars:          parseEnvFlags(submitEnvVars),
				DependsOn:        submitDependsOn,
				DependencyMode:   submitDependencyMode,
				Array:            submitArray,
				Partition:        submitPartition,
				Account:          submitAccount,
			})
			if err != nil {
				log.Fatalf("Submit failed: %v", err)
			}
			if resp.ArrayId != "" {
				fmt.Printf("Array submitted!\n  Array:    %s\n  Tasks:    %d\n  Status:   %s\n",
					resp.ArrayId, len(resp.JobIds), resp.Status)
				fmt.Printf("  First:    %s\n  Last:     %s\n",
					resp.JobIds[0], resp.JobIds[len(resp.JobIds)-1])
				fmt.Println("  Each task gets TASCH_ARRAY_TASK_ID in its environment.")
				return
			}
			fmt.Printf("Job submitted!\n  ID:       %s\n  Status:   %s\n", resp.JobId, resp.Status)
			if requirement != "true" {
				fmt.Printf("  Requires: %s\n", requirement)
			}
			if len(submitDependsOn) > 0 {
				fmt.Printf("  After:    %s\n", strings.Join(submitDependsOn, ", "))
			}
			if submitGPUs > 0 {
				fmt.Printf("  GPUs:     %d\n", submitGPUs)
			}
			if submitWalltime > 0 {
				fmt.Printf("  Walltime: %ds\n", submitWalltime)
			}
		},
	}
	submitCmd.Flags().Int32VarP(&submitPriority, "priority", "p", 0, "Job priority (lower = higher, default: 10)")
	submitCmd.Flags().StringVarP(&submitUser, "user", "u", "", "Username for fairshare tracking")
	submitCmd.Flags().Int32VarP(&submitWalltime, "walltime", "w", 0, "Max execution time in seconds (0 = no limit)")
	submitCmd.Flags().Int32Var(&submitGPUs, "gpus", 0, "Number of GPUs required")
	submitCmd.Flags().Int32Var(&submitCPUs, "cpus", 0, "CPU cores to reserve (0 = infer from the CEL requirement)")
	submitCmd.Flags().Int32Var(&submitMemoryMB, "memory", 0, "Memory to reserve in MB (0 = infer from the CEL requirement)")
	submitCmd.Flags().StringSliceVarP(&submitEnvVars, "env", "e", nil, "Environment variables (KEY=VALUE)")
	submitCmd.Flags().StringSliceVar(&submitDependsOn, "depends-on", nil,
		"Job IDs that must finish first; each must already exist")
	submitCmd.Flags().StringVar(&submitDependencyMode, "dependency-mode", "",
		"Which outcome releases the job: afterok (default), afterany, afternotok")
	submitCmd.Flags().StringVar(&submitPartition, "partition", "",
		"Partition to run in (default: the cluster's default partition)")
	submitCmd.Flags().StringVar(&submitAccount, "account", "",
		"Account to charge (default: your first account); must be one you belong to")
	submitCmd.Flags().StringVar(&submitArray, "array", "",
		"Submit as an array: \"1-100\", \"1-100%5\" to run 5 at a time, or \"1,4,7\"")
	submitCmd.Flags().StringVar(&submitOS, "os", "",
		"Run only on this OS: linux, windows, darwin")
	submitCmd.Flags().StringVar(&submitArch, "arch", "",
		"Run only on this CPU architecture: amd64, arm64")
	submitCmd.Flags().StringVar(&submitPlatform, "platform", "",
		"Shorthand for --os and --arch: windows/amd64, linux/arm64")

	// --- train ---
	var trainNodes int32
	var trainGPUsPerNode int32
	var trainRequirement string
	var trainPriority int32
	var trainUser string
	var trainWalltime int32
	var trainMasterPort int32
	var trainEnvVars []string
	var trainOS, trainArch, trainPlatform string

	var trainPartition, trainAccount string
	trainCmd := &cobra.Command{
		Use:   "train [command]",
		Short: "Submit a distributed training job across multiple nodes",
		Long: `Submit a distributed training job that runs the same command on N nodes.
Auto-injected env vars: $RANK, $WORLD_SIZE, $MASTER_ADDR, $MASTER_PORT, $LOCAL_RANK, $NPROC_PER_NODE

A gang must land on identical machines to talk to itself, so --os/--arch/--platform constrain every
rank: a job that placed rank 0 on Linux and rank 1 on Windows would never connect.`,
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			requirement, err := composeRequirement(trainRequirement, trainOS, trainArch, trainPlatform)
			if err != nil {
				log.Fatalf("%v", err)
			}

			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			resp, err := client.SubmitDistributedJob(context.Background(), &pb.SubmitDistributedJobRequest{
				CelRequirement:  requirement,
				Command:         args[0],
				NumNodes:        trainNodes,
				GpusPerNode:     trainGPUsPerNode,
				Priority:        trainPriority,
				User:            trainUser,
				WalltimeSeconds: trainWalltime,
				MasterPort:      trainMasterPort,
				Partition:       trainPartition,
				Account:         trainAccount,
				EnvVars:         parseEnvFlags(trainEnvVars),
			})
			if err != nil {
				log.Fatalf("Submit distributed job failed: %v", err)
			}

			fmt.Printf("Distributed training job submitted!\n")
			fmt.Printf("  Group ID:       %s\n", resp.GroupId)
			fmt.Printf("  Nodes:          %d\n", trainNodes)
			fmt.Printf("  GPUs/node:      %d\n", trainGPUsPerNode)
			fmt.Printf("  Requires:       %s\n", requirement)
			fmt.Printf("  Status:         %s\n", resp.Status)
			fmt.Printf("  Rank jobs:      %s\n", strings.Join(resp.JobIds, ", "))
			fmt.Printf("\nMonitor:\n")
			for i, jid := range resp.JobIds {
				fmt.Printf("  tasch jobs logs %s    # rank %d\n", jid, i)
			}
		},
	}
	trainCmd.Flags().Int32Var(&trainNodes, "nodes", 2, "Number of nodes")
	trainCmd.Flags().Int32Var(&trainGPUsPerNode, "gpus-per-node", 1, "GPUs per node")
	trainCmd.Flags().StringVar(&trainRequirement, "requirement", "ad.gpu_count >= 1", "CEL expression for node matching")
	trainCmd.Flags().Int32VarP(&trainPriority, "priority", "p", 0, "Job priority")
	trainCmd.Flags().StringVarP(&trainUser, "user", "u", "", "Username")
	trainCmd.Flags().Int32VarP(&trainWalltime, "walltime", "w", 0, "Max execution time in seconds")
	trainCmd.Flags().Int32Var(&trainMasterPort, "master-port", 29500, "DDP coordination port")
	trainCmd.Flags().StringSliceVarP(&trainEnvVars, "env", "e", nil, "Environment variables (KEY=VALUE)")
	trainCmd.Flags().StringVar(&trainPartition, "partition", "", "Node pool to run in (default: the cluster's default partition)")
	trainCmd.Flags().StringVar(&trainAccount, "account", "", "Account to charge (default: your first account)")
	trainCmd.Flags().StringVar(&trainOS, "os", "", "Run every rank on this OS: linux, windows, darwin")
	trainCmd.Flags().StringVar(&trainArch, "arch", "", "Run every rank on this CPU architecture: amd64, arm64")
	trainCmd.Flags().StringVar(&trainPlatform, "platform", "",
		"Shorthand for --os and --arch: windows/amd64, linux/arm64")

	// --- cancel ---
	cancelCmd := &cobra.Command{
		Use:   "cancel [job_id]",
		Short: "Cancel a queued or running job",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			resp, err := client.CancelJob(context.Background(), &pb.CancelJobRequest{JobId: args[0]})
			if err != nil {
				log.Fatalf("Cancel failed: %v", err)
			}
			fmt.Printf("Job %s: %s — %s\n", resp.JobId, resp.Status, resp.Message)
		},
	}

	// --- status (job detail) ---
	statusCmd := &cobra.Command{
		Use:   "status [job_id]",
		Short: "Get the status and result of a specific job",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			resp, err := client.GetJobStatus(context.Background(), &pb.GetJobStatusRequest{JobId: args[0]})
			if err != nil {
				log.Fatalf("Failed to get job status: %v", err)
			}
			if resp.State == "NOT_FOUND" {
				fmt.Printf("Job %s not found.\n", args[0])
				return
			}

			fmt.Printf("Job %s\n", resp.JobId)
			fmt.Printf("  State:   %s\n", resp.State)
			fmt.Printf("  Command: %s\n", resp.Command)
			if resp.GroupId != "" {
				fmt.Printf("  Group:   %s\n", resp.GroupId)
			}
			if resp.ArrayId != "" {
				fmt.Printf("  Array:   %s (task %d)\n", resp.ArrayId, resp.ArrayIndex)
			}
			if resp.Partition != "" {
				fmt.Printf("  Part:    %s\n", resp.Partition)
			}
			if resp.Account != "" {
				fmt.Printf("  Account: %s\n", resp.Account)
			}
			if len(resp.DependsOn) > 0 {
				fmt.Printf("  After:   %s\n", strings.Join(resp.DependsOn, ", "))
			}
			if resp.BlockedReason != "" {
				fmt.Printf("  Blocked: %s\n", resp.BlockedReason)
			}
			if resp.WorkerNode != "" {
				fmt.Printf("  Worker:  %s\n", resp.WorkerNode)
			}
			if resp.SubmitTime > 0 {
				fmt.Printf("  Submit:  %s\n", time.Unix(resp.SubmitTime, 0).Format(time.RFC3339))
			}
			if resp.StartTime > 0 {
				fmt.Printf("  Start:   %s\n", time.Unix(resp.StartTime, 0).Format(time.RFC3339))
			}
			if resp.EndTime > 0 {
				fmt.Printf("  End:     %s\n", time.Unix(resp.EndTime, 0).Format(time.RFC3339))
				if resp.StartTime > 0 {
					dur := time.Unix(resp.EndTime, 0).Sub(time.Unix(resp.StartTime, 0))
					fmt.Printf("  Duration: %s\n", dur.Round(time.Millisecond))
				}
			}
			if resp.Output != "" {
				fmt.Printf("  Output:\n    %s\n", strings.ReplaceAll(strings.TrimSpace(resp.Output), "\n", "\n    "))
			}
			if resp.Error != "" {
				fmt.Printf("  Error:   %s\n", resp.Error)
			}
		},
	}

	// --- logs ---
	var logsFollow bool

	logsCmd := &cobra.Command{
		Use:   "logs [job_id]",
		Short: "Stream execution logs for a job",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			stream, err := client.StreamLogs(context.Background(), &pb.LogStreamRequest{JobId: args[0]})
			if err != nil {
				log.Fatalf("Failed to stream logs: %v", err)
			}
			for {
				entry, err := stream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil {
					if !logsFollow {
						break
					}
					log.Fatalf("Stream error: %v", err)
				}
				ts := time.UnixMilli(entry.Timestamp).Format("15:04:05.000")
				fmt.Printf("[%s] [%s] %s\n", ts, entry.Level, entry.Message)
			}
		},
	}
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "Follow log output")

	// --- failed (dead letter queue) ---
	failedCmd := &cobra.Command{
		Use:   "failed",
		Short: "Show jobs that exhausted all retries (dead letter queue)",
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			resp, err := client.ListJobs(context.Background(), &pb.ListJobsRequest{StateFilter: "DEAD_LETTER"})
			if err == nil {
				if len(resp.Jobs) == 0 {
					fmt.Println("No dead letter jobs found.")
					return
				}
				fmt.Printf("--- Dead Letter Queue (%d jobs) ---\n", len(resp.Jobs))
				fmt.Printf("%-18s %-12s %-10s %-15s %s\n", "JOB_ID", "STATE", "USER", "WORKER", "COMMAND")
				fmt.Println(strings.Repeat("-", 70))
				for _, j := range resp.Jobs {
					command := j.Command
					if len(command) > 25 {
						command = command[:22] + "..."
					}
					fmt.Printf("%-18s %-12s %-10s %-15s %s\n", j.JobId, j.State, j.User, j.WorkerNode, command)
				}
				return
			}

			// Fallback: local BoltDB
			storeImport, err := store.Open(config.StorePath())
			if err != nil {
				// Fallback: list FAILED jobs from gRPC
				listJobs(client, "FAILED")
				return
			}
			defer func() { _ = storeImport.Close() }()

			deadLetters, err := storeImport.LoadDeadLetters()
			if err != nil || len(deadLetters) == 0 {
				fmt.Println("No dead letter jobs found.")
				return
			}

			fmt.Printf("--- Dead Letter Queue (%d jobs) ---\n", len(deadLetters))
			fmt.Printf("%-18s %-10s %-6s %s\n", "JOB_ID", "USER", "TRIES", "ERROR")
			fmt.Println(strings.Repeat("-", 60))
			for _, j := range deadLetters {
				errMsg := j.Error
				if len(errMsg) > 30 {
					errMsg = errMsg[:27] + "..."
				}
				fmt.Printf("%-18s %-10s %-6d %s\n", j.ID, j.User, j.RetryCount, errMsg)
			}
		},
	}

	// Wire up subcommands
	jobsCmd.AddCommand(submitCmd, trainCmd, cancelCmd, statusCmd, logsCmd, failedCmd)

	return jobsCmd
}

// fetchJobs follows pagination so callers see a complete list.
//
// limit caps the number of jobs returned; 0 means every page. The server pages responses
// because an unpaged listing on a busy cluster can exceed gRPC's receive limit and fail
// outright, so the client has to walk them.
func fetchJobs(client pb.SchedulerServiceClient, stateFilter string, limit int) ([]*pb.JobInfo, int32) {
	var (
		all   []*pb.JobInfo
		token string
		total int32
	)
	for {
		resp, err := client.ListJobs(context.Background(), &pb.ListJobsRequest{
			StateFilter: stateFilter, PageToken: token,
		})
		if err != nil {
			log.Fatalf("Failed to list jobs: %v", err)
		}
		total = resp.TotalMatching
		all = append(all, resp.Jobs...)

		if limit > 0 && len(all) >= limit {
			return all[:limit], total
		}
		if resp.NextPageToken == "" {
			return all, total
		}
		token = resp.NextPageToken
	}
}

func listJobs(client pb.SchedulerServiceClient, stateFilter string) {
	jobs, total := fetchJobs(client, stateFilter, jobsLimit)
	if len(jobs) == 0 {
		fmt.Println("No jobs found.")
		return
	}

	fmt.Printf("%-18s %-12s %-10s %-15s %-6s %-14s %s\n", "JOB_ID", "STATE", "USER", "WORKER", "PRI", "GROUP", "COMMAND")
	fmt.Println(strings.Repeat("-", 110))
	for _, j := range jobs {
		command := j.Command
		if len(command) > 25 {
			command = command[:22] + "..."
		}
		group := j.GroupId
		if group == "" {
			group = "-"
		}
		fmt.Printf("%-18s %-12s %-10s %-15s %-6d %-14s %s\n",
			j.JobId, j.State, j.User, j.WorkerNode, j.Priority, group, command)
	}
	if int32(len(jobs)) < total {
		fmt.Printf("\nShowing %d of %d jobs. Use --limit 0 for all.\n", len(jobs), total)
	}
}
