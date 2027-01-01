package daemon

import (
	"context"
	"reflect"
	"testing"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/version"
	"google.golang.org/protobuf/proto"
)

func TestWhoAmI(t *testing.T) {
	m := newTestMaster(t, withTeams("account"))
	for _, tc := range []struct {
		ctx  context.Context
		want *pb.WhoAmIResponse
	}{
		{userCtx("alice"), &pb.WhoAmIResponse{Name: "alice", Role: "user", Accounts: []string{"research"}}},
		{userCtx("stranger"), &pb.WhoAmIResponse{Name: "stranger", Role: "user"}},
		{adminCtx(), &pb.WhoAmIResponse{Name: "root", Role: "admin"}},
	} {
		tc.want.AuthEnabled, tc.want.Version, tc.want.JobVisibility = true, version.Version, "account"
		got, err := m.WhoAmI(tc.ctx, &pb.WhoAmIRequest{})
		if err != nil || !proto.Equal(got, tc.want) {
			t.Errorf("WhoAmI = %v, %v; want %v", got, err, tc.want)
		}
	}

	open := newTestMaster(t)
	got, err := open.WhoAmI(auth.WithPrincipal(context.Background(), auth.Anonymous), &pb.WhoAmIRequest{})
	if err != nil || got.AuthEnabled || got.Role != "admin" || got.JobVisibility != "own" {
		t.Errorf("with login off: %v, %v", got, err)
	}
}

func TestListAccounts(t *testing.T) {
	m := newTestMaster(t, withTeams("own"))
	running := m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{
		CelRequirement: "true", Command: "x", GpusRequired: 2, CpusRequired: 4, MemoryRequiredMb: 1024})
	m.startJob(t, running, "node-a")
	m.submit(t, userCtx("bob"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", GpusRequired: 1})
	m.submit(t, userCtx("dave"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})

	list := func(ctx context.Context) map[string]*pb.AccountInfo {
		t.Helper()
		resp, err := m.ListAccounts(ctx, &pb.ListAccountsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]*pb.AccountInfo{}
		for _, a := range resp.Accounts {
			out[a.Name] = a
		}
		return out
	}

	company := &pb.AccountInfo{Name: "company", RunningJobs: 1, QueuedJobs: 2, Gpus: 2, Cpus: 4, MemoryMb: 1024, MaxGpus: 64}
	research := &pb.AccountInfo{Name: "research", Parent: "company", Member: true, Users: []string{"alice", "bob"},
		RunningJobs: 1, QueuedJobs: 1, Gpus: 2, Cpus: 4, MemoryMb: 1024, MaxQueuedJobs: 50}

	got := list(userCtx("alice"))
	if len(got) != 2 || !proto.Equal(got["company"], company) || !proto.Equal(got["research"], research) {
		t.Errorf("alice sees %v", got)
	}
	if got := list(userCtx("stranger")); len(got) != 0 {
		t.Errorf("someone in no account sees %v", got)
	}
	got = list(adminCtx())
	if len(got) != 3 || len(got["company"].Users) != 1 || got["research"].Member {
		t.Errorf("an admin sees %v", got)
	}
}

func TestListPartitions(t *testing.T) {
	m := newTestMaster(t, withTeams("own"), func(c *config.Config) {
		c.Partitions = []config.PartitionConfig{
			{Name: "main", Default: true, NodeSelector: "ad.gpu_count == 0", MaxRunningJobs: 9,
				MaxWalltimeSeconds: 3600, DefaultWalltimeSeconds: 60},
			{Name: "gpu", AllowedAccounts: []string{"company"}},
			{Name: "private", AllowedAccounts: []string{"sales"}},
			{Name: "vip", AllowedUsers: []string{"alice"}},
		}
	})
	names := func(ctx context.Context) (out []string) {
		t.Helper()
		resp, err := m.ListPartitions(ctx, &pb.ListPartitionsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range resp.Partitions {
			out = append(out, p.Name)
			if want := (&pb.PartitionInfo{Name: "main", IsDefault: true, NodeSelector: "ad.gpu_count == 0",
				MaxRunningJobs: 9, MaxWalltimeSeconds: 3600, DefaultWalltimeSeconds: 60}); p.Name == "main" && !proto.Equal(p, want) {
				t.Errorf("main = %v, want %v", p, want)
			}
		}
		return out
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{"alice", userCtx("alice"), []string{"main", "gpu", "vip"}},
		{"dave", userCtx("dave"), []string{"main", "gpu", "private"}},
		{"stranger", userCtx("stranger"), []string{"main"}},
		{"login off", auth.WithPrincipal(context.Background(), auth.Anonymous), []string{"main", "gpu", "private", "vip"}},
	} {
		if got := names(tc.ctx); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s may use %v, want %v", tc.name, got, tc.want)
		}
	}
}
