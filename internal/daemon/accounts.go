package daemon

import (
	"context"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
)

// ListAccounts returns limits and current use: of every account to an admin, and to anyone else of
// their own accounts and those above, whose limits apply to them too.
func (s *schedulerServer) ListAccounts(ctx context.Context, _ *pb.ListAccountsRequest) (*pb.ListAccountsResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	p := auth.FromContext(ctx)
	admin := p.Role == auth.RoleAdmin

	// Counted as quotas are, so that the numbers explain why a job waits.
	running := s.policy.AccountUsage(s.queue.RunningJobs())
	queued := s.policy.AccountUsage(s.queue.QueuedJobs())

	resp := &pb.ListAccountsResponse{}
	for _, a := range s.policy.Accounts() {
		if !admin && !s.policy.IsWithin(p.Name, a.Name) {
			continue
		}
		used := running[a.Name]
		info := &pb.AccountInfo{
			Name: a.Name, Parent: a.Parent, Member: s.policy.IsMember(p.Name, a.Name),
			RunningJobs: int32(used.Jobs), QueuedJobs: int32(queued[a.Name].Jobs),
			Gpus: int32(used.GPUs), Cpus: int32(used.CPUs), MemoryMb: int64(used.MemoryMB),
			MaxRunningJobs: int32(a.MaxRunningJobs), MaxQueuedJobs: int32(a.MaxQueuedJobs),
			MaxGpus: int32(a.MaxGPUs), MaxCpus: int32(a.MaxCPUs), MaxMemoryMb: int64(a.MaxMemoryMB),
		}
		if admin || info.Member {
			info.Users = a.Users
		}
		resp.Accounts = append(resp.Accounts, info)
	}
	return resp, nil
}

// ListPartitions returns the partitions the caller may submit to.
func (s *schedulerServer) ListPartitions(ctx context.Context, _ *pb.ListPartitionsRequest) (*pb.ListPartitionsResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	p := auth.FromContext(ctx)
	resp := &pb.ListPartitionsResponse{}
	for _, part := range s.policy.Partitions() {
		// With login off the caller may submit under any name, so every partition is open to them.
		if p != auth.Anonymous && !s.policy.MayUsePartition(p.Name, part.Name) {
			continue
		}
		resp.Partitions = append(resp.Partitions, &pb.PartitionInfo{
			Name: part.Name, IsDefault: part.Default, NodeSelector: part.NodeSelector,
			MaxRunningJobs: int32(part.MaxRunningJobs), MaxWalltimeSeconds: int32(part.MaxWalltimeSeconds),
			DefaultWalltimeSeconds: int32(part.DefaultWalltimeSeconds), Preemptible: part.Preemptible,
		})
	}
	return resp, nil
}
