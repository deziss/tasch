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
		opts func(*OfflineOptions)
		want []string
	}{
		{"entry the FSM refuses", []*raft.Log{
			entry(t, 1, 1, now, enqueue("j1")), entry(t, 2, 1, now, enqueue("j1"))}, nil,
			[]string{"entry 2", "term 1", "enqueue", "already exists"}},
		{"unknown command", []*raft.Log{
			entry(t, 1, 1, now, &Command{Type: "from_the_future"})}, nil,
			[]string{"entry 1", "from_the_future"}},
		{"unreadable entry", []*raft.Log{
			{Index: 1, Term: 1, Type: raft.LogCommand, Data: []byte("{")}}, nil,
			[]string{"entry 1", "decode"}},
		{"unknown entry type", []*raft.Log{{Index: 1, Term: 1, Type: 99}}, nil,
			[]string{"entry 1", "type"}},
		{"gap", []*raft.Log{
			entry(t, 1, 1, now, enqueue("j1")), entry(t, 3, 1, now, enqueue("j3"))}, nil,
			[]string{"entry 2", "missing"}},
		{"log without its beginning", []*raft.Log{entry(t, 7, 1, now, enqueue("j7"))}, nil,
			[]string{"entry 1", "missing"}},
		{"term going backwards", []*raft.Log{
			entry(t, 1, 3, now, enqueue("j1")), entry(t, 2, 2, now, enqueue("j2"))}, nil,
			[]string{"entry 2", "term"}},
		{"nothing at all", nil, nil, []string{"no Raft state"}},
		{"queue limit of the cluster", []*raft.Log{
			entry(t, 1, 1, now, enqueue("j1")), entry(t, 2, 1, now, enqueue("j2"))},
			func(o *OfflineOptions) { o.MaxQueueSize = 1 },
			[]string{"entry 2", "queue full"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeLog(t, dir, tc.logs...)
			opts := offlineOpts
			if tc.opts != nil {
				tc.opts(&opts)
			}
			_, err := ReadOffline(dir, opts)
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
