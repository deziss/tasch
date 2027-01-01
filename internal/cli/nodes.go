package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/spf13/cobra"
)

// NodesCmd returns the `tasch nodes` command.
func NodesCmd(cfgLoader func() *config.Config) *cobra.Command {
	cmd := nodesListCmd(cfgLoader)
	cmd.AddCommand(cordonCmd(cfgLoader, true))
	cmd.AddCommand(cordonCmd(cfgLoader, false))
	cmd.AddCommand(drainCmd(cfgLoader))
	cmd.AddCommand(forgetCmd(cfgLoader))
	return cmd
}

func nodesListCmd(cfgLoader func() *config.Config) *cobra.Command {
	var groupBy string
	cmd := &cobra.Command{
		Use:   "nodes",
		Short: "Show cluster nodes and hardware",
		Long: `Show cluster nodes and hardware.

--groupby summarises the fleet by one attribute, which is how you check that the Windows pool you
just onboarded actually joined before submitting jobs with --os windows.`,
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			resp, err := client.WorkerStatus(context.Background(), &pb.WorkerStatusRequest{})
			if err != nil {
				log.Fatalf("Failed to get cluster status: %v", err)
			}

			fmt.Println("--- Cluster Nodes ---")
			if len(resp.WorkerNodes) == 0 {
				fmt.Println("No active workers found.")
				return
			}

			if groupBy != "" {
				if err := renderGrouped(resp, groupBy); err != nil {
					log.Fatalf("%v", err)
				}
				return
			}

			for _, nodeID := range sortedNodeNames(resp.WorkerNodes) {
				ad := resp.WorkerNodes[nodeID]
				var p map[string]interface{}
				if err := json.Unmarshal([]byte(ad), &p); err != nil {
					fmt.Printf("Node: %s\n  ClassAd: %s\n", nodeID, ad)
					continue
				}

				gpuCount := 0
				if gc, ok := p["gpu_count"].(float64); ok {
					gpuCount = int(gc)
				}

				// Say plainly whether the node is taking work. An idle cluster with a full queue
				// was previously only diagnosable by reading the master's logs.
				state := resp.NodeState[nodeID]
				fmt.Printf("Node: %s  [%s]\n", nodeID, nodeStatus(state))
				fmt.Printf("  OS: %v | Arch: %v | Cores: %v | Memory: %vMB | GPUs: %d\n",
					p["os"], p["architecture"], p["cpu_cores"], p["total_memory_mb"], gpuCount)
				if product := adString(p, "os_product"); product != "" {
					server := ""
					if isServer, ok := p["os_is_server"].(bool); ok && isServer {
						server = ", server"
					}
					fmt.Printf("  %s %s%s\n", product, adString(p, "os_build"), server)
				}
				fmt.Printf("  Running: %d job(s) | GPUs in use: %d/%d\n",
					state.GetRunningJobs(), state.GetGpusAllocated(), gpuCount)
				if state.GetCordoned() {
					fmt.Printf("  Cordoned: %s\n", state.GetCordonReason())
				}
				if state.GetCircuitBroken() {
					fmt.Printf("  Circuit breaker tripped after repeated failures; will retry automatically\n")
				}

				if gpuCount > 0 {
					vendor := ""
					if v, ok := p["gpu_vendor"].(string); ok {
						vendor = v
					}
					if models, ok := p["gpu_models"].([]interface{}); ok {
						for i, m := range models {
							memStr := ""
							if mems, ok := p["gpu_memory_mb"].([]interface{}); ok && i < len(mems) {
								memStr = fmt.Sprintf(" (%vMB)", mems[i])
							}
							fmt.Printf("    GPU %d: %v%s\n", i, m, memStr)
						}
					}
					versionLabel := "CUDA"
					versionField := "cuda_version"
					if vendor == "amd" {
						versionLabel = "ROCm"
						versionField = "rocm_version"
					}
					if ver, ok := p[versionField].(string); ok && ver != "" {
						fmt.Printf("    %s: %s\n", versionLabel, ver)
					}
				}
			}
		},
	}
	cmd.Flags().StringVar(&groupBy, "groupby", "",
		"Summarise by attribute: os, arch, platform, os_family, os_product, os_is_server")
	return cmd
}

// nodeStatus says whether a node is taking work, and if not, why.
func nodeStatus(state *pb.NodeSchedulingState) string {
	switch {
	case state.GetDown():
		return "DOWN since " + time.Unix(state.GetLastSeen(), 0).Format(time.DateTime)
	case state.GetCordoned():
		return "CORDONED"
	case state.GetCircuitBroken():
		return "CIRCUIT-BROKEN"
	}
	return "READY"
}

// groupAttributes maps --groupby onto the ClassAd key it means.
//
// "arch" is accepted alongside "architecture" because that is what people type, and the mismatch is
// exactly the sort of thing that makes an operator give up on a flag in a hurry.
var groupAttributes = map[string]string{
	"os":           "os",
	"arch":         "architecture",
	"architecture": "architecture",
	"platform":     "platform",
	"os_family":    "os_family",
	"os_product":   "os_product",
	"os_is_server": "os_is_server",
}

// renderGrouped prints the fleet grouped by one attribute, with a per-group capability summary.
//
// The point is to answer "what can this cluster actually run?" in one screen: how many Windows boxes,
// how many of them are servers, how much GPU capacity the group has.
func renderGrouped(resp *pb.WorkerStatusResponse, groupBy string) error {
	key, ok := groupAttributes[groupBy]
	if !ok {
		names := make([]string, 0, len(groupAttributes))
		for k := range groupAttributes {
			names = append(names, k)
		}
		sort.Strings(names)
		return fmt.Errorf("unknown --groupby %q; use one of: %s", groupBy, strings.Join(names, ", "))
	}

	type group struct {
		nodes      []string
		cores      int
		memoryMB   uint64
		gpus       int
		notReady   int
		attributes []string
	}
	groups := make(map[string]*group)
	unknown := 0

	for _, nodeID := range sortedNodeNames(resp.WorkerNodes) {
		var p map[string]interface{}
		if err := json.Unmarshal([]byte(resp.WorkerNodes[nodeID]), &p); err != nil {
			unknown++
			continue
		}
		name := groupValue(p, key)
		g := groups[name]
		if g == nil {
			g = &group{}
			groups[name] = g
		}
		g.nodes = append(g.nodes, nodeID)
		if cores, ok := p["cpu_cores"].(float64); ok {
			g.cores += int(cores)
		}
		if mem, ok := p["total_memory_mb"].(float64); ok {
			g.memoryMB += uint64(mem)
		}
		if gpu, ok := p["gpu_count"].(float64); ok {
			g.gpus += int(gpu)
		}
		if state := resp.NodeState[nodeID]; state != nil && (state.GetDown() || state.GetCordoned() || state.GetCircuitBroken()) {
			g.notReady++
		}
		if key != "os_product" {
			if product := adString(p, "os_product"); product != "" {
				g.attributes = append(g.attributes, product)
			}
		}
	}

	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		g := groups[name]
		fmt.Printf("\n%s (%d node%s)\n", name, len(g.nodes), plural(len(g.nodes)))
		fmt.Printf("  %d cores, %s, %d GPU%s", g.cores, humanMB(g.memoryMB), g.gpus, plural(g.gpus))
		if g.notReady > 0 {
			fmt.Printf(", %d not accepting jobs", g.notReady)
		}
		fmt.Println()
		if variants := distinctSorted(g.attributes); len(variants) > 0 && len(variants) < len(g.nodes) {
			fmt.Printf("  %s\n", strings.Join(variants, ", "))
		}
		for _, n := range g.nodes {
			fmt.Printf("    %s\n", n)
		}
	}
	if unknown > 0 {
		fmt.Printf("\n%d node(s) reported an unreadable ClassAd.\n", unknown)
	}
	return nil
}

// groupValue renders the attribute a node should be grouped under, tolerating a node that does not
// report it: an old worker build must show up as "(unknown)" rather than vanish from the listing.
func groupValue(p map[string]interface{}, key string) string {
	switch key {
	case "os_is_server":
		if v, ok := p[key].(bool); ok {
			if v {
				return "server"
			}
			return "workstation"
		}
		return "(unknown)"
	default:
		if s := adString(p, key); s != "" {
			return s
		}
		return "(unknown)"
	}
}

// adString reads a string attribute from a ClassAd.
func adString(p map[string]interface{}, key string) string {
	if s, ok := p[key].(string); ok {
		return s
	}
	return ""
}

// sortedNodeNames makes the listing deterministic. Go randomises map iteration, so an unsorted node
// list reads as a different cluster on every run.
func sortedNodeNames(nodes map[string]string) []string {
	names := make([]string, 0, len(nodes))
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// humanMB renders a memory total the way an operator reads it.
func humanMB(mb uint64) string {
	switch {
	case mb >= 1024*1024:
		return fmt.Sprintf("%.1f TB", float64(mb)/1024/1024)
	case mb >= 1024:
		return fmt.Sprintf("%.0f GB", float64(mb)/1024)
	default:
		return fmt.Sprintf("%d MB", mb)
	}
}

// distinctSorted returns the unique values in order.
func distinctSorted(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// cordonCmd builds `tasch nodes cordon` and `tasch nodes uncordon`.
func cordonCmd(cfgLoader func() *config.Config, cordon bool) *cobra.Command {
	use, short := "uncordon <node>", "Return a node to scheduling rotation"
	if cordon {
		use, short = "cordon <node>", "Stop scheduling new jobs onto a node"
	}

	var reason string
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Long: short + ".\n\n" +
			"Cordoning stops new dispatches but lets the jobs already running finish. Use\n" +
			"`tasch nodes drain` to cancel them as well. Cordons survive a master restart.",
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			resp, err := client.CordonNode(context.Background(), &pb.CordonNodeRequest{
				NodeName: args[0], Cordon: cordon, Reason: reason,
			})
			if err != nil {
				log.Fatalf("Failed: %v", err)
			}
			fmt.Printf("%s: %s\n", resp.NodeName, resp.Message)
		},
	}
	if cordon {
		cmd.Flags().StringVar(&reason, "reason", "", "Why the node is being taken out of service")
	}
	return cmd
}

// drainCmd builds `tasch nodes drain`.
func drainCmd(cfgLoader func() *config.Config) *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "drain <node>",
		Short: "Cordon a node and cancel the jobs running on it",
		Long: "Cordon a node and cancel the jobs running on it.\n\n" +
			"Use before rebooting or decommissioning a machine. Cancelled jobs are not retried,\n" +
			"so drain deliberately loses their work; cordon alone if you can wait for them.",
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			resp, err := client.CordonNode(context.Background(), &pb.CordonNodeRequest{
				NodeName: args[0], Cordon: true, Drain: true, Reason: reason,
			})
			if err != nil {
				log.Fatalf("Failed: %v", err)
			}
			fmt.Printf("%s: %s\n", resp.NodeName, resp.Message)
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Why the node is being drained")
	return cmd
}

// forgetCmd builds `tasch nodes forget`.
func forgetCmd(cfgLoader func() *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "forget <node>",
		Short: "Remove a node that is down from the list of nodes",
		Long: "Remove a node that is down from the list of nodes, along with its cordon.\n\n" +
			"Use after retiring a machine. A node that is still up is refused, and one that\n" +
			"comes back is listed again.",
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			cfg := cfgLoader()
			client, conn := GetClient(cfg)
			defer func() { _ = conn.Close() }()

			if _, err := client.ForgetNode(context.Background(), &pb.ForgetNodeRequest{NodeName: args[0]}); err != nil {
				log.Fatalf("Failed: %v", err)
			}
			fmt.Printf("%s: forgotten\n", args[0])
		},
	}
}

// ClusterStatus prints the master cluster's composition and current leader.
func ClusterStatus(cfg *config.Config) {
	client, conn := GetClient(cfg)
	defer func() { _ = conn.Close() }()

	resp, err := client.ClusterStatus(context.Background(), &pb.ClusterStatusRequest{})
	if err != nil {
		log.Fatalf("Failed to get cluster status: %v", err)
	}

	if !resp.HaEnabled {
		fmt.Println("High availability is disabled: this is a single master.")
		fmt.Printf("  Node: %s\n", resp.NodeId)
		fmt.Println("\nLosing this host stops the cluster until it comes back. See docs/SETUP.md")
		fmt.Println("to run several masters with automatic failover.")
		return
	}

	fmt.Printf("--- Master Cluster ---\nLeader: %s (%s)\n\n", resp.LeaderId, resp.LeaderAddress)
	fmt.Printf("%-16s %-24s %-10s %s\n", "NODE_ID", "ADDRESS", "ROLE", "SUFFRAGE")
	for _, m := range resp.Members {
		role := "follower"
		if m.Leader {
			role = "LEADER"
		}
		fmt.Printf("%-16s %-24s %-10s %s\n", m.NodeId, m.Address, role, m.Suffrage)
	}

	// A cluster needs a majority to make progress, so say plainly how much slack is left.
	tolerated := (len(resp.Members) - 1) / 2
	fmt.Printf("\n%d masters; can lose %d and keep scheduling.\n", len(resp.Members), tolerated)
}
