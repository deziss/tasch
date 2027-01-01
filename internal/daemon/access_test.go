package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/ha"
	"google.golang.org/grpc/codes"
)

// withTeams: alice and bob are in research, carol only in the account above it.
func withTeams(visibility string) testMasterOption {
	return func(c *config.Config) {
		c.Auth.Enabled = true
		c.JobVisibility = visibility
		c.Accounts = []config.AccountConfig{
			{Name: "company", Users: []string{"carol"}, MaxGPUs: 64},
			{Name: "research", Parent: "company", Users: []string{"alice", "bob"}, MaxQueuedJobs: 50},
			{Name: "sales", Parent: "company", Users: []string{"dave"}},
		}
	}
}

// logStream collects what StreamLogs sends and ends the stream after the first line.
type logStream struct {
	pb.SchedulerService_StreamLogsServer
	ctx    context.Context
	cancel context.CancelFunc
}

func (s *logStream) Context() context.Context { return s.ctx }
func (s *logStream) Send(*pb.LogMessage) error {
	s.cancel()
	return errStreamDone
}

var errStreamDone = errors.New("seen enough")

// canSee reports whether status, list, log stream and log tail show the job to the caller. They must agree.
func canSee(t *testing.T, m *testMaster, ctx context.Context, id string) bool {
	t.Helper()
	got, err := m.GetJobStatus(ctx, &pb.GetJobStatusRequest{JobId: id})
	status := err == nil && got.State != "NOT_FOUND"

	resp, err := m.ListJobs(ctx, &pb.ListJobsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, j := range resp.Jobs {
		listed = listed || j.JobId == id
	}

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	streamed := errors.Is(m.StreamLogs(&pb.LogStreamRequest{JobId: id}, &logStream{ctx: sctx, cancel: cancel}), errStreamDone)

	_, err = m.tailLogs(ctx, id, 10)
	tailed := err == nil

	if status != listed || status != streamed || status != tailed {
		t.Errorf("status shows it: %v, list: %v, log stream: %v, log tail: %v", status, listed, streamed, tailed)
	}
	return status
}

func TestWhoSeesAJob(t *testing.T) {
	for _, tc := range []struct {
		visibility, user string
		want             bool
	}{
		{"own", "alice", true},
		{"own", "bob", false},
		{"account", "alice", true},
		{"account", "bob", true},
		{"account", "carol", false}, // only in the account above
		{"account", "dave", false},
		{"account", "stranger", false},
	} {
		t.Run(tc.visibility+"/"+tc.user, func(t *testing.T) {
			m := newTestMaster(t, withTeams(tc.visibility))
			id := m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
			if got := canSee(t, m, userCtx(tc.user), id); got != tc.want {
				t.Errorf("sees it: %v, want %v", got, tc.want)
			}
			if !canSee(t, m, adminCtx(), id) {
				t.Error("an admin does not see it")
			}
		})
	}
}

func TestAJobWithoutAnAccountStaysPrivate(t *testing.T) {
	m := newTestMaster(t, withTeams("account"))
	id := m.submit(t, userCtx("stranger"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	if canSee(t, m, userCtx("alice"), id) || canSee(t, m, userCtx("other-stranger"), id) {
		t.Error("a job that belongs to no account is visible to others")
	}
}

func TestSeeingAJobIsNotEnoughToCancelIt(t *testing.T) {
	m := newTestMaster(t, withTeams("account"))
	id := m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})

	_, err := m.CancelJob(userCtx("bob"), &pb.CancelJobRequest{JobId: id})
	if codeOf(err) != codes.PermissionDenied {
		t.Errorf("a teammate's cancel = %v, want PermissionDenied", err)
	}
	_, err = m.CancelJob(userCtx("dave"), &pb.CancelJobRequest{JobId: id})
	if codeOf(err) != codes.NotFound {
		t.Errorf("a cancel by someone who cannot see it = %v, want NotFound", err)
	}
	if j, _ := m.queue.GetJob(id); j.State != "QUEUED" {
		t.Errorf("the job is %s", j.State)
	}
}

// standbyStore is the store of a master that is not the leader.
type standbyStore struct{ ha.Store }

func (standbyStore) IsLeader() bool     { return false }
func (standbyStore) LeaderHint() string { return "master-2" }

func TestAStandbyNamesTheLeader(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	m.state = standbyStore{m.state}
	ctx := adminCtx()
	for name, call := range map[string]func() error{
		"CancelJob":  func() error { _, err := m.CancelJob(ctx, &pb.CancelJobRequest{JobId: id}); return err },
		"CancelJobs": func() error { _, err := m.CancelJobs(ctx, &pb.CancelJobsRequest{JobIds: []string{id}}); return err },
		"WhoAmI":     func() error { _, err := m.WhoAmI(ctx, &pb.WhoAmIRequest{}); return err },
		"ClusterSummary": func() error {
			_, err := m.ClusterSummary(ctx, &pb.ClusterSummaryRequest{})
			return err
		},
		"ListAccounts": func() error {
			_, err := m.ListAccounts(ctx, &pb.ListAccountsRequest{})
			return err
		},
		"ListPartitions": func() error {
			_, err := m.ListPartitions(ctx, &pb.ListPartitionsRequest{})
			return err
		},
	} {
		err := call()
		if codeOf(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "not the leader") ||
			!strings.Contains(err.Error(), "master-2") {
			t.Errorf("%s = %v, want FailedPrecondition naming master-2", name, err)
		}
	}
	if j, _ := m.queue.GetJob(id); j.State != "QUEUED" {
		t.Errorf("a standby made the job %s", j.State)
	}
}
