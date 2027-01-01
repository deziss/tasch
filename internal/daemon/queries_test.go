package daemon

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

func listed(t *testing.T, m *testMaster, who string, req *pb.ListJobsRequest) *pb.ListJobsResponse {
	t.Helper()
	ctx := adminCtx()
	if who != "" {
		ctx = userCtx(who)
	}
	resp, err := m.ListJobs(ctx, req)
	if err != nil {
		t.Fatalf("ListJobs(%v): %v", req, err)
	}
	return resp
}

func jobIDs(resp *pb.ListJobsResponse) []string {
	var ids []string
	for _, j := range resp.Jobs {
		ids = append(ids, j.JobId)
	}
	return ids
}

// addJob has the index and the disk hold a job in any state, as if it had got there by itself.
func (m *testMaster) addJob(j *scheduler.Job) {
	if j.SubmitTime.IsZero() {
		j.SubmitTime = time.Now()
	}
	m.index.Put(j)
	m.persist.Job(j.Copy())
}

func TestListJobsPassesOnEveryFilter(t *testing.T) {
	m := newTestMaster(t)
	base := time.Now().Add(-10 * time.Hour).Truncate(time.Second)
	at := func(h int) time.Time { return base.Add(time.Duration(h) * time.Hour) }
	m.addJob(&scheduler.Job{ID: "a", State: "QUEUED", User: "alice", Account: "vision", Partition: "gpu", SubmitTime: at(1), Priority: 9})
	m.addJob(&scheduler.Job{ID: "b", State: "RUNNING", User: "bob", WorkerNode: "node-b", ArrayID: "arr", SubmitTime: at(2), StartTime: at(4)})
	m.addJob(&scheduler.Job{ID: "c", State: "RUNNING", User: "bob", Account: "speech", GroupID: "dj", SubmitTime: at(3), StartTime: at(3)})
	m.addJob(&scheduler.Job{ID: "d", State: "FAILED", User: "bob", Command: "Train.py", SubmitTime: at(4), StartTime: at(4), EndTime: at(5)})
	for name, tc := range map[string]struct {
		req  *pb.ListJobsRequest
		want string
	}{
		"nothing":          {&pb.ListJobsRequest{}, "d c b a"},
		"state_filter":     {&pb.ListJobsRequest{StateFilter: "running"}, "c b"},
		"odd state_filter": {&pb.ListJobsRequest{StateFilter: "odd"}, ""},
		"states":           {&pb.ListJobsRequest{States: []string{"queued", "FAILED"}}, "d a"},
		"user_filter":      {&pb.ListJobsRequest{UserFilter: "alice"}, "a"},
		"search":           {&pb.ListJobsRequest{Search: "train"}, "d"},
		"accounts":         {&pb.ListJobsRequest{Accounts: []string{"vision", "speech"}}, "c a"},
		"partition":        {&pb.ListJobsRequest{Partition: "gpu"}, "a"},
		"node":             {&pb.ListJobsRequest{Node: "node-b"}, "b"},
		"array_id":         {&pb.ListJobsRequest{ArrayId: "arr"}, "b"},
		"group_id":         {&pb.ListJobsRequest{GroupId: "dj"}, "c"},
		"submitted_after":  {&pb.ListJobsRequest{SubmittedAfter: at(3).Unix()}, "d c"},
		"submitted_before": {&pb.ListJobsRequest{SubmittedBefore: at(3).Unix()}, "b a"},
		"finished_after":   {&pb.ListJobsRequest{FinishedAfter: at(5).Unix()}, "d"},
		"finished later":   {&pb.ListJobsRequest{FinishedAfter: at(5).Unix() + 1}, ""},
		"oldest":           {&pb.ListJobsRequest{Sort: pb.JobSort_JOB_SORT_OLDEST}, "a b c d"},
		"priority":         {&pb.ListJobsRequest{Sort: pb.JobSort_JOB_SORT_PRIORITY}, "b c d a"},
		"longest":          {&pb.ListJobsRequest{Sort: pb.JobSort_JOB_SORT_LONGEST, States: []string{"RUNNING"}}, "c b"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := listed(t, m, "", tc.req)
			if got := strings.Join(jobIDs(resp), " "); got != tc.want || int(resp.TotalMatching) != len(resp.Jobs) {
				t.Errorf("got %q (total %d), want %q", got, resp.TotalMatching, tc.want)
			}
		})
	}
}

func TestListJobsRefusesWhatItCannotAnswer(t *testing.T) {
	m := newTestMaster(t)
	for range 3 {
		m.submit(t, adminCtx(), simpleJob())
	}
	token := listed(t, m, "", &pb.ListJobsRequest{PageSize: 1}).NextPageToken
	for name, req := range map[string]*pb.ListJobsRequest{
		"both state fields":       {StateFilter: "QUEUED", States: []string{"QUEUED"}},
		"unknown state":           {States: []string{"QUEUED", "ODD"}},
		"dead letters and others": {States: []string{"QUEUED", "DEAD_LETTER"}},
		"longest of all states":   {Sort: pb.JobSort_JOB_SORT_LONGEST},
		"longest of two states":   {Sort: pb.JobSort_JOB_SORT_LONGEST, States: []string{"RUNNING", "QUEUED"}},
		"unknown sort":            {Sort: 99},
		"token of another query":  {PageToken: token, Search: "x"},
		"token of an old client":  {PageToken: "100"},
	} {
		if _, err := m.ListJobs(adminCtx(), req); codeOf(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
}

// The scheduler forgets a finished job after half an hour. The list must not.
func TestFinishedJobsStayListed(t *testing.T) {
	m := newTestMaster(t)
	done := m.submit(t, adminCtx(), simpleJob())
	m.report(t, m.startJob(t, done, "node-a"), true, "")
	if n, err := m.state.PruneTerminal(-time.Second); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	m.addJob(&scheduler.Job{ID: "old", State: "FAILED", SubmitTime: old, EndTime: old})

	resp := listed(t, m, "", &pb.ListJobsRequest{})
	if got := jobIDs(resp); !slices.Equal(got, []string{done}) || resp.TotalMatching != 1 {
		t.Errorf("listed %v, total %d", got, resp.TotalMatching)
	}
	if week := time.Since(time.Unix(resp.HistorySince, 0)); week.Round(time.Minute) != 7*24*time.Hour {
		t.Errorf("history goes back %s", week)
	}

	// Also after a restart.
	m, _ = restarted(t, m)
	waiting := m.submit(t, adminCtx(), simpleJob())
	if got := jobIDs(listed(t, m, "", &pb.ListJobsRequest{})); !slices.Equal(got, []string{waiting, done}) {
		t.Errorf("after a restart: %v", got)
	}
}

func TestPruneHistoryDropsOldJobs(t *testing.T) {
	db := openStore(t)
	m := newTestMaster(t)
	m.store = db
	old, now := time.Now().Add(-8*24*time.Hour), time.Now()
	jobs := map[string]*scheduler.Job{"old": {ID: "old", State: "FAILED", EndTime: old}, "new": {ID: "new", State: "FAILED", EndTime: now}}
	if err := db.SaveChanges(&store.Changes{Jobs: jobs}); err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		m.index.Put(j)
	}
	m.pruneHistory()
	if rows, err := db.LoadHistory(time.Time{}); err != nil || len(rows) != 1 || rows[0].ID != "new" {
		t.Errorf("on disk: %v %v", rows, err)
	}
	if n := m.index.Prune(now.Add(time.Hour)); n != 1 {
		t.Errorf("%d rows were left in memory, want 1", n)
	}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// A full disk keeps the history from being written, but the records are all there.
func TestTheListIsCompleteAlthoughTheHistoryCannotBeWritten(t *testing.T) {
	db := openStore(t)
	now := time.Now()
	saved := []*scheduler.Job{{ID: "a", State: "FAILED", SubmitTime: now, EndTime: now}, {ID: "b", State: "QUEUED", SubmitTime: now}}
	_ = db.Close() // every read and write now fails
	m := newTestMaster(t)
	fillIndex(m.index, db, saved, historyStart(m.cfg))
	if got := jobIDs(listed(t, m, "", &pb.ListJobsRequest{})); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("listed %v", got)
	}
}

func TestListJobsCollapsesArrays(t *testing.T) {
	m := newTestMaster(t)
	resp, err := m.SubmitJob(adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", Array: "0-4"})
	if err != nil {
		t.Fatal(err)
	}
	m.report(t, m.startJob(t, resp.JobIds[0], "node-a"), true, "")
	m.startJob(t, resp.JobIds[1], "node-a")
	single := m.submit(t, adminCtx(), simpleJob())

	list := listed(t, m, "", &pb.ListJobsRequest{Collapse: true})
	if got := jobIDs(list); list.TotalMatching != 2 || !slices.Equal(got, []string{single, resp.JobIds[4]}) {
		t.Fatalf("got %v, total %d", got, list.TotalMatching)
	}
	if list.Jobs[0].Tasks != nil {
		t.Error("a job on its own has task counts")
	}
	want := &pb.TaskCounts{Total: 5, Queued: 3, Running: 1, Completed: 1}
	if !proto.Equal(list.Jobs[1].Tasks, want) {
		t.Errorf("tasks %v, want %v", list.Jobs[1].Tasks, want)
	}
}

// Totals, counts and searches must not show that someone else's job exists.
func TestListsAndCountsHideOtherPeoplesJobs(t *testing.T) {
	m := newTestMaster(t)
	m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "mine"})
	theirs, err := m.SubmitJob(userCtx("bob"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "merger", Array: "0-2"})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []*pb.ListJobsRequest{{Search: "merger"}, {Search: "bob"}, {Search: theirs.JobIds[0]}, {UserFilter: "bob"},
		{ArrayId: theirs.ArrayId}, {ArrayId: theirs.ArrayId, Collapse: true}, {StateFilter: "DEAD_LETTER"}} {
		if resp := listed(t, m, "alice", req); resp.TotalMatching != 0 || len(resp.Jobs) != 0 || resp.NextPageToken != "" {
			t.Errorf("%v: %v", req, resp)
		}
	}
	if resp := listed(t, m, "alice", &pb.ListJobsRequest{Collapse: true}); resp.TotalMatching != 1 {
		t.Errorf("total %d", resp.TotalMatching)
	}
	mine, err := m.ClusterSummary(userCtx("alice"), &pb.ClusterSummaryRequest{})
	if err != nil || mine.Queued != 1 || mine.AllJobs {
		t.Errorf("alice's summary: %v %v", mine, err)
	}
	all, err := m.ClusterSummary(adminCtx(), &pb.ClusterSummaryRequest{})
	if err != nil || all.Queued != 4 || !all.AllJobs {
		t.Errorf("the admin's summary: %v %v", all, err)
	}
}

func TestDeadLettersCanBeListedAndFiltered(t *testing.T) {
	m := newTestMaster(t)
	m.store = openStore(t)
	long := time.Now().Add(-60 * 24 * time.Hour) // dead letters are kept for ever
	for i, user := range []string{"alice", "bob", "alice"} {
		if err := m.store.SaveDeadLetter(&scheduler.Job{ID: fmt.Sprint("d", i), User: user, State: "FAILED",
			Command: fmt.Sprint("cmd", i), SubmitTime: long.Add(time.Duration(i) * time.Second), EndTime: long}); err != nil {
			t.Fatal(err)
		}
	}
	first := listed(t, m, "alice", &pb.ListJobsRequest{StateFilter: "dead_letter", PageSize: 1})
	if first.TotalMatching != 2 || !slices.Equal(jobIDs(first), []string{"d2"}) || first.Jobs[0].State != "FAILED" || first.HistorySince != 0 {
		t.Errorf("first page: %v", first)
	}
	second := listed(t, m, "alice", &pb.ListJobsRequest{StateFilter: "dead_letter", PageSize: 1, PageToken: first.NextPageToken})
	if !slices.Equal(jobIDs(second), []string{"d0"}) || second.NextPageToken != "" {
		t.Errorf("second page: %v", second)
	}
	if got := listed(t, m, "", &pb.ListJobsRequest{States: []string{"DEAD_LETTER"}, Search: "cmd1"}); !slices.Equal(jobIDs(got), []string{"d1"}) {
		t.Errorf("search: %v", got)
	}
	if _, err := m.ListJobs(userCtx("alice"), &pb.ListJobsRequest{PageToken: first.NextPageToken}); codeOf(err) != codes.InvalidArgument {
		t.Errorf("a dead-letter token for the job list: %v", err)
	}
}

func TestClusterSummaryCounts(t *testing.T) {
	m := newTestMaster(t)
	ago := func(h int) time.Time { return time.Now().Add(-time.Duration(h) * time.Hour) }
	for i, j := range []*scheduler.Job{
		{State: "QUEUED", SubmitTime: ago(2)}, {State: "QUEUED", SubmitTime: ago(0)}, {State: "RUNNING", SubmitTime: ago(2)},
		{State: "FAILED", EndTime: ago(2)}, {State: "FAILED", EndTime: ago(30)}, {State: "FAILED", EndTime: ago(24 * 8)},
		{State: "COMPLETED", EndTime: ago(1)}, {State: "CANCELLED", EndTime: ago(1)},
	} {
		j.ID = fmt.Sprint(i)
		m.addJob(j)
	}
	got, err := m.ClusterSummary(adminCtx(), &pb.ClusterSummaryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if days := time.Since(time.Unix(got.HistorySince, 0)).Round(time.Minute); days != 7*24*time.Hour {
		t.Errorf("counts go back %s", days)
	}
	got.HistorySince = 0
	want := &pb.ClusterSummaryResponse{Queued: 2, Running: 1, Completed: 1, Failed: 2, Cancelled: 1,
		FailedLastDay: 1, WaitingOverHour: 1, AllJobs: true}
	if !proto.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}

	m.disk.fail()
	m.addJob(&scheduler.Job{ID: "x", State: "QUEUED"})
	waitUntil(t, func() bool { return m.persist.Err() != nil })
	if got, _ := m.ClusterSummary(adminCtx(), &pb.ClusterSummaryRequest{}); !strings.Contains(got.SavingError, "no space left") {
		t.Errorf("saving_error is %q", got.SavingError)
	}
}

// Fair share changes priorities without reporting each job as changed.
func TestTheListShowsRecalculatedPriorities(t *testing.T) {
	m := newTestMaster(t)
	a := m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", Priority: 10})
	b := m.submit(t, userCtx("bob"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", Priority: 10})
	if _, err := m.state.Reprioritize(map[string]int{"alice": 25}); err != nil {
		t.Fatal(err)
	}
	resp := listed(t, m, "", &pb.ListJobsRequest{Sort: pb.JobSort_JOB_SORT_PRIORITY})
	if !slices.Equal(jobIDs(resp), []string{b, a}) || resp.Jobs[1].Priority != 35 {
		t.Errorf("got %v", resp.Jobs)
	}
}

func TestTheListFollowsALoadedSnapshot(t *testing.T) {
	m := newTestMaster(t)
	m.submit(t, adminCtx(), simpleJob())
	m.queue.Reset([]*scheduler.Job{{ID: "other", State: "QUEUED", SubmitTime: time.Now()}}, nil)
	if got := jobIDs(listed(t, m, "", &pb.ListJobsRequest{})); !slices.Equal(got, []string{"other"}) {
		t.Errorf("listed %v", got)
	}
}
