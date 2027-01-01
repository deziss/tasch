package ha

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/hashicorp/raft"
	boltstore "github.com/hashicorp/raft-boltdb/v2"
)

var offlineOpts = OfflineOptions{
	Weights:     scheduler.DefaultFairshareWeights(),
	LockTimeout: 100 * time.Millisecond,
}

// StartSingle starts a one-member node that leads, for tests that need real files on disk.
func StartSingle(t *testing.T, dir string) *Node {
	t.Helper()
	node, err := Start(Config{
		NodeID: "m1", BindAddr: "127.0.0.1:0", DataDir: dir, Bootstrap: true,
	}, newTestFSM())
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for !node.IsLeader() {
		if time.Now().After(deadline) {
			t.Fatal("no leader")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return node
}

// TakeSnapshot snapshots now and drops the log behind it, as a long-running master would.
func (n *Node) TakeSnapshot(t *testing.T) {
	t.Helper()
	rc := n.raft.ReloadableConfig()
	rc.TrailingLogs = 1
	if err := n.raft.ReloadConfig(rc); err != nil {
		t.Fatal(err)
	}
	if err := n.raft.Snapshot().Error(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
}

func mustApply(t *testing.T, n *Node, cmds ...*Command) {
	t.Helper()
	for _, c := range cmds {
		if _, err := n.Apply(c); err != nil {
			t.Fatalf("%s: %v", c.Type, err)
		}
	}
}

// readTree returns every file under dir, to show that reading changed nothing.
func readTree(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		out[p], err = os.ReadFile(p)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func sameTree(t *testing.T, before, after map[string][]byte) {
	t.Helper()
	if len(before) != len(after) {
		t.Errorf("%d files before, %d after", len(before), len(after))
	}
	for p, data := range before {
		if !bytes.Equal(data, after[p]) {
			t.Errorf("%s changed", p)
		}
	}
}

func jobByID(jobs []*scheduler.Job, id string) *scheduler.Job {
	for _, j := range jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

func TestReadOfflineCombinesSnapshotAndLaterLog(t *testing.T) {
	dir := t.TempDir()
	node := StartSingle(t, dir)
	mustApply(t, node,
		&Command{Type: CmdEnqueue, Job: testJob("before")},
		&Command{Type: CmdCordon, Node: "n1", Reason: "fan", At: time.Now()},
		&Command{Type: CmdRecordUsage, User: "alice", Seconds: 10, CPUs: 1})
	node.TakeSnapshot(t)
	mustApply(t, node,
		&Command{Type: CmdEnqueue, Job: testJob("after")},
		&Command{Type: CmdDispatch, JobID: "before", Node: "n2"},
		&Command{Type: CmdRecordUsage, User: "alice", Seconds: 5, CPUs: 1},
		&Command{Type: CmdRegisterGroup, Group: &scheduler.JobGroup{GroupID: "g1"}},
		&Command{Type: CmdAddReservation, Reservation: &Reservation{ID: "r1", Nodes: []string{"n1"}}})
	wantIndex, wantTerm := node.raft.LastIndex(), node.raft.CurrentTerm()
	if err := node.Shutdown(); err != nil {
		t.Fatal(err)
	}
	before := readTree(t, dir)

	st, err := ReadOffline(dir, offlineOpts)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if st.LastIndex != wantIndex || st.LastTerm != wantTerm {
		t.Errorf("last = %d/%d, want %d/%d", st.LastIndex, st.LastTerm, wantIndex, wantTerm)
	}
	if st.SnapshotIndex == 0 || st.SnapshotIndex >= st.LastIndex {
		t.Errorf("snapshot index %d is not before the last index %d", st.SnapshotIndex, st.LastIndex)
	}
	if j := jobByID(st.Jobs, "before"); j == nil || j.State != scheduler.StateRunning || j.Attempt != 1 {
		t.Errorf("job from the snapshot = %+v, want it running after the later log entry", j)
	}
	if j := jobByID(st.Jobs, "after"); j == nil || j.State != scheduler.StateQueued {
		t.Errorf("job from the log = %+v", j)
	}
	if st.Usage["alice"] != 15 {
		t.Errorf("usage = %v, want 15", st.Usage["alice"])
	}
	if len(st.Groups) != 1 || len(st.Cordons) != 1 || len(st.Reservations) != 1 {
		t.Errorf("groups %d, cordons %d, reservations %d, want one each",
			len(st.Groups), len(st.Cordons), len(st.Reservations))
	}
	sameTree(t, before, readTree(t, dir))
}

func TestReadOfflineRefusesARunningMaster(t *testing.T) {
	dir := t.TempDir()
	node := StartSingle(t, dir)
	defer func() { _ = node.Shutdown() }()
	if _, err := ReadOffline(dir, offlineOpts); !errors.Is(err, store.ErrInUse) {
		t.Fatalf("err = %v, want ErrInUse", err)
	}
}

// writeLog builds a raft.db holding exactly these entries.
func writeLog(t *testing.T, dir string, logs ...*raft.Log) {
	t.Helper()
	s, err := boltstore.NewBoltStore(filepath.Join(dir, "raft.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StoreLogs(logs); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func entry(t *testing.T, index, term uint64, at time.Time, cmd *Command) *raft.Log {
	t.Helper()
	data, err := cmd.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return &raft.Log{Index: index, Term: term, Type: raft.LogCommand, Data: data, AppendedAt: at}
}

// The FSM stamps a finished job with the current time. Replayed days later, that would make every
// job in the log look as if it had run during the export.
func TestReadOfflineKeepsTheOriginalTimes(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	writeLog(t, dir,
		entry(t, 1, 1, t0, &Command{Type: CmdEnqueue, Job: testJob("j1")}),
		entry(t, 2, 1, t0.Add(time.Minute), &Command{Type: CmdDispatch, JobID: "j1", Node: "n1"}),
		entry(t, 3, 1, t0.Add(2*time.Minute), &Command{Type: CmdComplete, JobID: "j1", Success: true}))

	st, err := ReadOffline(dir, offlineOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	j := jobByID(st.Jobs, "j1")
	if j == nil {
		t.Fatal("job missing")
	}
	if !j.StartTime.Equal(t0.Add(time.Minute)) || !j.EndTime.Equal(t0.Add(2*time.Minute)) {
		t.Errorf("ran %s to %s, want %s to %s", j.StartTime, j.EndTime,
			t0.Add(time.Minute), t0.Add(2*time.Minute))
	}
}

// Pruning compares with the clock, so a replay must use the time of the entry. Jobs it removes are
// still returned, as history: after a snapshot transfer this may be their only copy.
func TestReadOfflinePrunesByTheTimeOfTheEntry(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	prune := &Command{Type: CmdPruneTerminal, MaxAgeSeconds: 1800}
	writeLog(t, dir,
		entry(t, 1, 1, t0, &Command{Type: CmdEnqueue, Job: testJob("old")}),
		entry(t, 2, 1, t0, &Command{Type: CmdEnqueue, Job: testJob("recent")}),
		entry(t, 3, 1, t0, &Command{Type: CmdCancel, JobID: "old"}),
		entry(t, 4, 1, t0.Add(50*time.Minute), &Command{Type: CmdCancel, JobID: "recent"}),
		entry(t, 5, 1, t0.Add(time.Hour), prune),
		// A late duplicate result for a job the cluster had already forgotten changes nothing.
		entry(t, 6, 1, t0.Add(time.Hour), &Command{Type: CmdComplete, JobID: "old", Success: true}))

	st, err := ReadOffline(dir, offlineOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if len(st.Jobs) != 1 || st.Jobs[0].ID != "recent" {
		t.Errorf("jobs = %v, want only the recent one", st.Jobs)
	}
	if len(st.Pruned) != 1 || st.Pruned[0].ID != "old" || st.Pruned[0].State != scheduler.StateCancelled ||
		!st.Pruned[0].EndTime.Equal(t0) {
		t.Errorf("pruned = %+v, want the old job as it was", st.Pruned)
	}
}

func TestReadOfflineRefusesWhatItCannotTrust(t *testing.T) {
	now := time.Now()
	enqueue := func(id string) *Command { return &Command{Type: CmdEnqueue, Job: testJob(id)} }
	tests := []struct {
		name string
		logs []*raft.Log
		want []string
	}{
		{"command the FSM cannot apply", []*raft.Log{
			entry(t, 1, 1, now, enqueue("j1")), entry(t, 2, 1, now, &Command{Type: CmdEnqueue})},
			[]string{"entry 2", "term 1", "enqueue", "no job"}},
		{"unknown command", []*raft.Log{
			entry(t, 1, 1, now, &Command{Type: "from_the_future"})},
			[]string{"entry 1", "from_the_future"}},
		{"unreadable entry", []*raft.Log{
			{Index: 1, Term: 1, Type: raft.LogCommand, Data: []byte("{")}},
			[]string{"entry 1", "decode"}},
		{"unknown entry type", []*raft.Log{{Index: 1, Term: 1, Type: 99}},
			[]string{"entry 1", "type"}},
		{"gap", []*raft.Log{
			entry(t, 1, 1, now, enqueue("j1")), entry(t, 3, 1, now, enqueue("j3"))},
			[]string{"entry 2", "missing"}},
		{"log without its beginning", []*raft.Log{entry(t, 7, 1, now, enqueue("j7"))},
			[]string{"entry 1", "missing"}},
		{"term going backwards", []*raft.Log{
			entry(t, 1, 3, now, enqueue("j1")), entry(t, 2, 2, now, enqueue("j2"))},
			[]string{"entry 2", "term"}},
		{"nothing at all", nil, []string{"no Raft state"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeLog(t, dir, tc.logs...)
			_, err := ReadOffline(dir, offlineOpts)
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

// snapshotDirs returns the snapshots, oldest first.
func snapshotDirs(t *testing.T, dir string) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(dir, "snapshots", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

func damageSnapshot(t *testing.T, snapshot string) {
	t.Helper()
	p := filepath.Join(snapshot, "state.bin")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0x01
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
}

// An older snapshot will do only if the log still holds everything after it.
func TestReadOfflineWithADamagedSnapshot(t *testing.T) {
	t.Run("log covers it", func(t *testing.T) {
		dir := t.TempDir()
		node := StartSingle(t, dir)
		mustApply(t, node, &Command{Type: CmdEnqueue, Job: testJob("j1")})
		if err := node.raft.Snapshot().Error(); err != nil { // keeps the log
			t.Fatal(err)
		}
		if err := node.Shutdown(); err != nil {
			t.Fatal(err)
		}
		damageSnapshot(t, snapshotDirs(t, dir)[0])

		st, err := ReadOffline(dir, offlineOpts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		if len(st.Jobs) != 1 {
			t.Errorf("jobs = %d, want 1", len(st.Jobs))
		}
		if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "checksum") {
			t.Errorf("warnings = %v, want one about the checksum", st.Warnings)
		}
	})
	t.Run("log was deleted", func(t *testing.T) {
		dir := t.TempDir()
		node := StartSingle(t, dir)
		mustApply(t, node, &Command{Type: CmdEnqueue, Job: testJob("j1")},
			&Command{Type: CmdEnqueue, Job: testJob("j2")})
		node.TakeSnapshot(t)
		if err := node.Shutdown(); err != nil {
			t.Fatal(err)
		}
		damageSnapshot(t, snapshotDirs(t, dir)[0])
		if _, err := ReadOffline(dir, offlineOpts); err == nil || !strings.Contains(err.Error(), "checksum") {
			t.Fatalf("err = %v, want it to name the damaged snapshot", err)
		}
	})
	t.Run("log ends before it", func(t *testing.T) {
		dir := t.TempDir()
		node := StartSingle(t, dir)
		mustApply(t, node, &Command{Type: CmdEnqueue, Job: testJob("j1")})
		if err := node.raft.Snapshot().Error(); err != nil {
			t.Fatal(err)
		}
		if err := node.Shutdown(); err != nil {
			t.Fatal(err)
		}
		// A snapshot received from the leader can be newer than anything in the local log.
		old := snapshotDirs(t, dir)[0]
		if err := os.Rename(old, filepath.Join(dir, "snapshots", "9-900-1")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "snapshots", "9-900-1", "meta.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadOffline(dir, offlineOpts); err == nil || !strings.Contains(err.Error(), "900") {
			t.Fatalf("err = %v, want it to name index 900", err)
		}
	})
}

func readLog(t *testing.T, opts OfflineOptions, logs ...*raft.Log) *OfflineState {
	t.Helper()
	dir := t.TempDir()
	writeLog(t, dir, logs...)
	st, err := ReadOffline(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// The cluster refused these when they were new, and went on.
func TestReadOfflineCountsWhatTheClusterRefused(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	limit := 2
	submit := func(id string) *Command {
		return &Command{Type: CmdEnqueue, Job: testJob(id), QueueLimit: &limit}
	}
	st := readLog(t, offlineOpts,
		entry(t, 1, 1, now, submit("j1")),
		entry(t, 2, 1, now, submit("j1")),
		entry(t, 3, 1, now, submit("j2")),
		entry(t, 4, 1, now, submit("j3")),
		entry(t, 5, 1, now, &Command{Type: CmdRequeue, JobID: "j1"}),
		entry(t, 6, 1, now, &Command{Type: CmdCancel, JobID: "j1"}),
		entry(t, 7, 1, now, &Command{Type: CmdRequeue, JobID: "j1"}),
		entry(t, 8, 1, now, &Command{Type: CmdRequeue, JobID: "nobody"}),
		entry(t, 9, 1, now, submit("j4")))
	if st.Refused != 5 {
		t.Errorf("refused = %d, want 5", st.Refused)
	}
	if len(st.Jobs) != 3 || jobByID(st.Jobs, "j3") != nil || jobByID(st.Jobs, "j4") == nil {
		t.Errorf("jobs = %v, want j1, j2 and j4", st.Jobs)
	}
	if len(st.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", st.Warnings)
	}
}

// An entry from before the limit was recorded is judged by today's configuration. If the limit was
// lowered since, that refuses a job the cluster accepted.
func TestReadOfflineWarnsWhenTheLimitIsAGuess(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	opts := offlineOpts
	opts.MaxQueueSize = 1
	st := readLog(t, opts,
		entry(t, 1, 1, now, &Command{Type: CmdEnqueue, Job: testJob("j1")}),
		entry(t, 2, 1, now, &Command{Type: CmdEnqueue, Job: testJob("j2")}))
	if st.Refused != 1 || len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "max_queue_size") {
		t.Errorf("refused %d, warnings %v, want one of each, naming max_queue_size", st.Refused, st.Warnings)
	}
}

func TestReadOfflineReplaysARetry(t *testing.T) {
	t0 := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	retry := func(id string, notBefore time.Time) *Command {
		return &Command{Type: CmdRetry, JobID: id, Attempt: 1, At: notBefore, Output: "out", Error: "boom"}
	}
	future := time.Now().Add(time.Hour).Truncate(time.Second)
	st := readLog(t, offlineOpts,
		entry(t, 1, 1, t0, &Command{Type: CmdEnqueueBatch, Jobs: []*scheduler.Job{testJob("waiting"), testJob("again")}}),
		entry(t, 2, 1, at(1), &Command{Type: CmdDispatch, JobID: "waiting", Node: "n1"}),
		entry(t, 3, 1, at(1), &Command{Type: CmdDispatch, JobID: "again", Node: "n1"}),
		entry(t, 4, 1, at(2), retry("waiting", future)),
		entry(t, 5, 1, at(2), retry("again", at(3))),
		entry(t, 6, 1, at(2), retry("again", at(9))), // a repeated report changes nothing
		entry(t, 7, 1, at(4), &Command{Type: CmdDispatch, JobID: "again", Node: "n2"}))

	w := jobByID(st.Jobs, "waiting")
	if w == nil || w.State != scheduler.StateQueued || w.RetryCount != 1 || !w.NotBefore.Equal(future) ||
		!w.StartTime.IsZero() || !w.EndTime.IsZero() || w.Error != "boom" {
		t.Errorf("waiting = %+v, want it queued until %s", w, future)
	}
	a := jobByID(st.Jobs, "again")
	if a == nil || a.State != scheduler.StateRunning || a.Attempt != 2 || a.RetryCount != 1 ||
		!a.NotBefore.IsZero() || !a.StartTime.Equal(at(4)) {
		t.Errorf("again = %+v, want its second attempt running since %s", a, at(4))
	}
	// Start confirmations are not in the log. Left set, the flag would tell an importer that no
	// worker ever started the job, and it would run twice.
	if a != nil && a.AwaitingStart {
		t.Error("a running job is exported as awaiting its start")
	}
}

// Dropping a failed job that another one waits for would release the one waiting.
func TestReadOfflineKeepsDependenciesWhenPruning(t *testing.T) {
	t0 := time.Now().Add(-48 * time.Hour)
	child := testJob("child")
	child.DependsOn = []string{"parent"}
	st := readLog(t, offlineOpts,
		entry(t, 1, 1, t0, &Command{Type: CmdEnqueue, Job: testJob("parent")}),
		entry(t, 2, 1, t0, &Command{Type: CmdEnqueue, Job: child}),
		entry(t, 3, 1, t0, &Command{Type: CmdCancel, JobID: "parent"}),
		entry(t, 4, 1, t0.Add(time.Hour), &Command{Type: CmdPruneTerminal, MaxAgeSeconds: 1800}))
	if jobByID(st.Jobs, "parent") == nil || len(st.Pruned) != 0 {
		t.Errorf("jobs %v, pruned %v, want the parent kept", st.Jobs, st.Pruned)
	}
}

// Before v0.11.2 a result was recorded even if the job had just been requeued. Now it is not, so
// the job would run again after an import.
func TestReadOfflineWarnsAboutAResultForAQueuedJob(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	st := readLog(t, offlineOpts,
		entry(t, 1, 1, now, &Command{Type: CmdEnqueue, Job: testJob("j1")}),
		entry(t, 2, 1, now, &Command{Type: CmdDispatch, JobID: "j1", Node: "n1"}),
		entry(t, 3, 1, now, &Command{Type: CmdRequeueRunning, JobID: "j1"}),
		entry(t, 4, 1, now, &Command{Type: CmdComplete, JobID: "j1", Success: true}))
	if j := jobByID(st.Jobs, "j1"); j == nil || j.State != scheduler.StateQueued {
		t.Errorf("job = %+v, want it queued, as a restarted master has it", j)
	}
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "j1") {
		t.Errorf("warnings = %v, want one naming j1", st.Warnings)
	}
}
