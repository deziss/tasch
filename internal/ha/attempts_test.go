package ha

import (
	"bytes"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
)

func wantAttempt(t *testing.T, job *scheduler.Job, i int, outcome, reason string) {
	t.Helper()
	if job == nil || len(job.Attempts) <= i {
		t.Fatalf("no attempt %d on %+v", i, job)
	}
	if a := job.Attempts[i]; a.Outcome != outcome || a.Reason != reason {
		t.Errorf("attempt %d is %s (%q), want %s (%q)", a.Number, a.Outcome, a.Reason, outcome, reason)
	}
}

func TestStoresRecordAttemptsAlike(t *testing.T) {
	local := scheduler.NewGlobalScheduler()
	cluster := newTestCluster(t, 1)

	for name, store := range map[string]Store{
		"direct":     NewDirect(local, scheduler.NewFairshareCalculator(), NewCordons(), NewReservations()),
		"replicated": NewReplicated(cluster.nodes[0]),
	} {
		t.Run(name, func(t *testing.T) {
			if err := store.Enqueue(testJob("j1")); err != nil {
				t.Fatal(err)
			}
			_, attempt, _ := store.Dispatch("j1", "node-a")
			job, ok := store.RequeueRunning("j1", attempt, scheduler.AttemptPreempted, "made room for j2")
			if !ok {
				t.Fatal("RequeueRunning refused the running attempt")
			}
			wantAttempt(t, job, 0, scheduler.AttemptPreempted, "made room for j2")
			store.Dispatch("j1", "node-b")
			if job, ok, _ = store.CancelFor("j1", "too long"); !ok {
				t.Fatal("CancelFor refused a running job")
			}
			wantAttempt(t, job, 1, scheduler.AttemptCancelled, "too long")
		})
	}
}

func TestSnapshotKeepsTheAttempts(t *testing.T) {
	original := newTestFSM()
	apply(t, original, &Command{Type: CmdEnqueue, Job: testJob("j1")})
	apply(t, original, &Command{Type: CmdDispatch, JobID: "j1", Node: "node-a"})
	apply(t, original, &Command{Type: CmdRetry, JobID: "j1", Attempt: 1, Error: "exit 1"})
	apply(t, original, &Command{Type: CmdDispatch, JobID: "j1", Node: "node-b"})

	snapshot, err := original.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	sink := &memorySink{}
	if err := snapshot.Persist(sink); err != nil {
		t.Fatal(err)
	}
	restored := newTestFSM()
	if err := restored.Restore(io.NopCloser(bytes.NewReader(sink.Bytes()))); err != nil {
		t.Fatal(err)
	}
	job, _ := restored.Queue().GetJob("j1")
	wantAttempt(t, job, 0, scheduler.AttemptFailed, "exit 1")
	wantAttempt(t, job, 1, scheduler.AttemptRunning, "")
}

// Entries from before v0.11.3 do not say why the job was requeued.
func TestAnOldRequeueReplaysAsNotStarted(t *testing.T) {
	f := newTestFSM()
	apply(t, f, &Command{Type: CmdEnqueue, Job: testJob("j1")})
	apply(t, f, &Command{Type: CmdDispatch, JobID: "j1", Node: "node-a"})
	apply(t, f, &Command{Type: CmdRequeueRunning, JobID: "j1"})
	job, _ := f.Queue().GetJob("j1")
	wantAttempt(t, job, 0, scheduler.AttemptNotStarted, "")
}

// An export replays old entries now, but the attempts ran when the entries were written.
func TestReadOfflineKeepsTheTimesOfAttempts(t *testing.T) {
	t0 := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	st := readLog(t, offlineOpts,
		entry(t, 1, 1, at(0), &Command{Type: CmdEnqueue, Job: testJob("j1")}),
		entry(t, 2, 1, at(1), &Command{Type: CmdDispatch, JobID: "j1", Node: "n1"}),
		entry(t, 3, 1, at(2), &Command{Type: CmdRetry, JobID: "j1", Attempt: 1, At: at(3), Error: "exit 1"}),
		entry(t, 4, 1, at(4), &Command{Type: CmdDispatch, JobID: "j1", Node: "n2"}),
		entry(t, 5, 1, at(5), &Command{Type: CmdComplete, JobID: "j1", Success: true}))
	job := jobByID(st.Jobs, "j1")
	if job == nil || len(job.Attempts) != 2 {
		t.Fatalf("exported %+v, want two attempts", job)
	}
	var got []time.Time
	for _, a := range job.Attempts {
		got = append(got, a.StartTime.UTC(), a.EndTime.UTC())
	}
	want := []time.Time{at(1).UTC(), at(2).UTC(), at(4).UTC(), at(5).UTC()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("attempts ran\n got %v\nwant %v", got, want)
	}
}
