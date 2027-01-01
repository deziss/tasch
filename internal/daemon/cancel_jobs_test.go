package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/ha"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
)

func (m *testMaster) submitArray(t *testing.T, ctx context.Context, spec string) (string, []string) {
	t.Helper()
	resp, err := m.SubmitJob(ctx, &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", Array: spec})
	if err != nil {
		t.Fatal(err)
	}
	return resp.ArrayId, resp.JobIds
}

func counts(r *pb.CancelJobsResponse) [3]int32 {
	return [3]int32{r.GetCancelled(), r.GetAlreadyFinished(), r.GetFailed()}
}

// cancelsFor drains a worker's stream and returns the jobs it was told to stop.
func cancelsFor(ch <-chan *pb.DispatchMessage) (ids []string) {
	for {
		select {
		case msg := <-ch:
			if msg.Action == "cancel" {
				ids = append(ids, msg.JobId)
			}
		default:
			slices.Sort(ids)
			return ids
		}
	}
}

func TestCancelJobsNeedsExactlyOneSelector(t *testing.T) {
	m := newTestMaster(t)
	for name, req := range map[string]*pb.CancelJobsRequest{
		"nothing":   {},
		"two":       {JobIds: []string{"a"}, ArrayId: "b"},
		"other two": {ArrayId: "a", GroupId: "b"},
		"1,001 IDs": {JobIds: make([]string, 1001)},
	} {
		if _, err := m.CancelJobs(adminCtx(), req); codeOf(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
}

func TestCancelJobsReportsEachKindOfJob(t *testing.T) {
	m := newTestMaster(t, withTeams("account"))
	sent := connectWorkers(t, m, "node-a")
	sub := func(user string) string {
		return m.submit(t, userCtx(user), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x"})
	}
	queued, running, finished := sub("alice"), sub("alice"), sub("alice")
	m.startJob(t, running, "node-a")
	m.startJob(t, finished, "node-a")
	m.state.Complete(finished, true, "", "")
	teammates, hidden := sub("bob"), sub("dave")

	resp, err := m.CancelJobs(userCtx("alice"), &pb.CancelJobsRequest{
		JobIds: []string{queued, running, finished, teammates, hidden, "unknown", queued}})
	if err != nil {
		t.Fatal(err)
	}
	if counts(resp) != [3]int32{2, 1, 3} {
		t.Errorf("cancelled, finished, failed = %v, want 2, 1, 3", counts(resp))
	}
	why := map[string]string{}
	for _, f := range resp.Failures {
		why[f.JobId] = f.Message
	}
	if !strings.Contains(why[teammates], "bob") {
		t.Errorf("a teammate's job: %q", why[teammates])
	}
	// Someone else's job must read exactly like one that does not exist.
	if got, want := why[hidden], strings.ReplaceAll(why["unknown"], "unknown", hidden); got != want || got == "" {
		t.Errorf("a hidden job: %q, an unknown one: %q", got, why["unknown"])
	}
	for id, want := range map[string]string{queued: "CANCELLED", running: "CANCELLED", finished: "COMPLETED",
		teammates: "QUEUED", hidden: "QUEUED"} {
		if got := m.stateOf(id); got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	if got := cancelsFor(sent["node-a"]); !slices.Equal(got, []string{running}) {
		t.Errorf("the worker was told to stop %v, want %s only", got, running)
	}
}

func TestCancelAnArray(t *testing.T) {
	m := newTestMaster(t, withTeams("account"))
	sent := connectWorkers(t, m, "node-a")
	array, ids := m.submitArray(t, userCtx("alice"), "0-5")
	_, others := m.submitArray(t, userCtx("alice"), "0-1")
	m.startJob(t, ids[0], "node-a")
	m.startJob(t, ids[1], "node-a")
	m.state.Complete(ids[1], true, "", "")

	// Who cannot see it learns nothing, and who can only see it changes nothing.
	_, hidden := m.CancelJobs(userCtx("dave"), &pb.CancelJobsRequest{ArrayId: array})
	_, unknown := m.CancelJobs(userCtx("dave"), &pb.CancelJobsRequest{ArrayId: "none"})
	if codeOf(hidden) != codes.NotFound || codeOf(unknown) != codes.NotFound ||
		hidden.Error() != strings.ReplaceAll(unknown.Error(), "none", array) {
		t.Errorf("hidden: %v; unknown: %v", hidden, unknown)
	}
	resp, err := m.CancelJobs(userCtx("bob"), &pb.CancelJobsRequest{ArrayId: array})
	if err != nil || counts(resp) != [3]int32{0, 0, 6} {
		t.Errorf("a teammate: %v, %v; want 6 failures", resp, err)
	}

	resp, err = m.CancelJobs(userCtx("alice"), &pb.CancelJobsRequest{ArrayId: array})
	if err != nil || counts(resp) != [3]int32{5, 1, 0} {
		t.Fatalf("the owner: %v, %v; want 5 cancelled and 1 finished", resp, err)
	}
	if got := cancelsFor(sent["node-a"]); !slices.Equal(got, []string{ids[0]}) {
		t.Errorf("told to stop %v, want %s", got, ids[0])
	}
	for _, id := range others {
		if m.stateOf(id) != "QUEUED" {
			t.Error("a task of another array was cancelled")
		}
	}

	// Repeating it is harmless.
	resp, err = m.CancelJobs(userCtx("alice"), &pb.CancelJobsRequest{ArrayId: array})
	if err != nil || counts(resp) != [3]int32{0, 6, 0} {
		t.Errorf("again: %v, %v; want 6 finished", resp, err)
	}
}

func TestCancelADistributedJob(t *testing.T) {
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)), member("node-b", nodeAd(8, 16000, 0)))
	connectWorkers(t, m, "node-a", "node-b")
	gang, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{
		CelRequirement: "true", Command: "train", NumNodes: 2})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := m.CancelJobs(adminCtx(), &pb.CancelJobsRequest{GroupId: gang.GroupId})
	if err != nil || counts(resp) != [3]int32{2, 0, 0} {
		t.Fatalf("%v, %v; want 2 cancelled", resp, err)
	}
	if g, _ := m.queue.GetGroup(gang.GroupId); g.State != "FAILED" {
		t.Errorf("the group is %s, so the scheduler keeps trying to start it", g.State)
	}
	dispatchGangGroups(m.schedulerServer)
	if n := len(m.queue.RunningJobs()); n != 0 {
		t.Errorf("%d ranks started after the cancel", n)
	}
}

func TestCancellingAnArrayIsOneSave(t *testing.T) {
	m := newTestMaster(t)
	array, ids := m.submitArray(t, adminCtx(), "0-199")
	saves := func() int {
		m.disk.mu.Lock()
		defer m.disk.mu.Unlock()
		return m.disk.saves
	}
	before := saves()
	if _, err := m.CancelJobs(adminCtx(), &pb.CancelJobsRequest{ArrayId: array}); err != nil {
		t.Fatal(err)
	}
	if n := saves() - before; n != 1 {
		t.Errorf("%d saves, want 1", n)
	}
	for _, id := range ids {
		if got := m.disk.state(id); got != "CANCELLED" {
			t.Fatalf("confirmed, but %s is %q on disk", id, got)
		}
	}
}

func TestABulkCancelThatCannotBeSavedIsNotConfirmed(t *testing.T) {
	m := newTestMaster(t)
	array, _ := m.submitArray(t, adminCtx(), "0-2")
	m.disk.fail()
	if _, err := m.CancelJobs(adminCtx(), &pb.CancelJobsRequest{ArrayId: array}); codeOf(err) != codes.Unavailable {
		t.Errorf("with a full disk: %v, want Unavailable", err)
	}
}

// A task caught between its dispatch and the save of it must not reach the worker.
func TestCancelAnArrayWhileItsTasksAreDispatched(t *testing.T) {
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(64, 64000, 0)))
	sent := connectWorkers(t, m, "node-a")
	array, ids := m.submitArray(t, adminCtx(), "0-9")

	m.disk.stall()
	ticked := make(chan struct{})
	go func() { schedulingTick(m.schedulerServer); close(ticked) }()
	waitUntil(t, func() bool { return len(m.queue.RunningJobs()) > 0 })

	type answer struct {
		resp *pb.CancelJobsResponse
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		resp, err := m.CancelJobs(adminCtx(), &pb.CancelJobsRequest{ArrayId: array})
		answered <- answer{resp, err}
	}()
	waitUntil(t, func() bool { return len(m.queue.ListJobs("CANCELLED")) == len(ids) })
	m.disk.heal()

	a := <-answered
	<-ticked
	if a.err != nil || counts(a.resp) != [3]int32{int32(len(ids)), 0, 0} {
		t.Errorf("%v, %v; want %d cancelled", a.resp, a.err, len(ids))
	}
	for len(sent["node-a"]) > 0 {
		if msg := <-sent["node-a"]; msg.Action == "execute" {
			t.Errorf("%s was started after it was cancelled", msg.JobId)
		}
	}
	for _, id := range ids {
		if got := m.stateOf(id); got != "CANCELLED" {
			t.Errorf("%s is %s", id, got)
		}
	}
}

// Results arriving during the cancel are kept, and every task is counted once.
func TestCancelAnArrayWhileItsTasksFinish(t *testing.T) {
	m := newTestMaster(t)
	connectWorkers(t, m, "node-a")
	array, ids := m.submitArray(t, adminCtx(), "0-99")
	var running []*scheduler.Job
	for _, id := range ids {
		running = append(running, m.startJob(t, id, "node-a"))
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for _, j := range running {
			_, _ = m.ReportResult(adminCtx(), &pb.ReportResultRequest{
				JobId: j.ID, WorkerNode: "node-a", Success: true, Attempt: j.Attempt})
		}
	})
	time.Sleep(time.Millisecond)
	resp, err := m.CancelJobs(adminCtx(), &pb.CancelJobsRequest{ArrayId: array})
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	completed := int32(len(m.queue.ListJobs("COMPLETED")))
	if resp.Cancelled+resp.AlreadyFinished != 100 || resp.AlreadyFinished != completed || resp.Failed != 0 {
		t.Errorf("%v, but %d completed", resp, completed)
	}
}

// Jobs leave memory soon after they finish, but the list still shows them.
func TestCancelJobsKnowsJobsFinishedLongAgo(t *testing.T) {
	m := newTestMaster(t, withTeams("own"))
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	m.store = db
	if err := db.SaveChanges(&store.Changes{Jobs: map[string]*scheduler.Job{
		"old": {ID: "old", User: "alice", State: scheduler.StateCompleted},
	}}); err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string][3]int32{"alice": {0, 1, 0}, "dave": {0, 0, 1}} {
		resp, err := m.CancelJobs(userCtx(user), &pb.CancelJobsRequest{JobIds: []string{"old"}})
		if err != nil || counts(resp) != want {
			t.Errorf("%s: %v, %v; want %v", user, resp, err, want)
		}
	}
}

// losesLeadership fails every cancel after the first few.
type losesLeadership struct {
	ha.Store
	left int
}

func (l *losesLeadership) Cancel(id string) (*scheduler.Job, bool, error) {
	if l.left == 0 {
		return nil, false, ha.ErrNotLeader{LeaderID: "master-2"}
	}
	l.left--
	return l.Store.Cancel(id)
}

func TestLosingLeadershipDuringABulkCancel(t *testing.T) {
	m := newTestMaster(t)
	sent := connectWorkers(t, m, "node-a")
	var ids []string
	for i := range 3 {
		id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: fmt.Sprint(i)})
		m.startJob(t, id, "node-a")
		ids = append(ids, id)
	}
	m.state = &losesLeadership{Store: m.state, left: 1}

	_, err := m.CancelJobs(adminCtx(), &pb.CancelJobsRequest{JobIds: ids})
	if codeOf(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "master-2") {
		t.Errorf("error = %v, want FailedPrecondition naming master-2", err)
	}
	if got := cancelsFor(sent["node-a"]); !slices.Equal(got, ids[:1]) {
		t.Errorf("told to stop %v, want the one that was cancelled, %s", got, ids[0])
	}
	_, err = m.CancelJob(adminCtx(), &pb.CancelJobRequest{JobId: ids[1]})
	if codeOf(err) != codes.FailedPrecondition {
		t.Errorf("single cancel = %v, want FailedPrecondition", err)
	}
}
