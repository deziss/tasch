package ha_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deziss/tasch/internal/export"
	"github.com/deziss/tasch/internal/ha"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
)

// A master that installs a snapshot never writes it to tasch.db, so an export that trusted that
// file would miss jobs.
func TestExportOfAStoppedClusterMaster(t *testing.T) {
	dir := t.TempDir()
	raftDir := filepath.Join(dir, "raft")
	node := ha.StartSingle(t, raftDir)
	repl := ha.NewReplicated(node)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(repl.Enqueue(&scheduler.Job{ID: "in-snapshot"}))
	node.TakeSnapshot(t)
	check(repl.Enqueue(&scheduler.Job{ID: "in-log"}))
	if err := repl.Enqueue(&scheduler.Job{ID: "in-log"}); !errors.Is(err, scheduler.ErrJobExists) {
		t.Fatalf("duplicate: err = %v, want ErrJobExists", err)
	}
	check(node.Shutdown())

	dbPath := filepath.Join(dir, "tasch.db")
	db, err := store.Open(dbPath)
	check(err)
	check(db.SaveJob(&scheduler.Job{ID: "in-log", State: scheduler.StateFailed})) // outdated
	check(db.SaveJob(&scheduler.Job{ID: "long-ago", State: scheduler.StateCompleted}))
	check(db.SaveJob(&scheduler.Job{ID: "stray", State: scheduler.StateQueued}))
	check(db.SaveDeadLetter(&scheduler.Job{ID: "dead"}))
	check(db.SaveFairshare(map[string]float64{"alice": 9}))
	check(db.SaveGroup(&scheduler.JobGroup{GroupID: "local-group"}))
	check(db.Close())

	files := []string{dbPath, filepath.Join(raftDir, "raft.db")}
	var before [][]byte
	for _, f := range files {
		data, err := os.ReadFile(f)
		check(err)
		before = append(before, data)
	}

	opts := export.Options{
		Output: filepath.Join(t.TempDir(), "state"), StorePath: dbPath,
		LockTimeout: 100 * time.Millisecond,
		Cluster:     &export.Cluster{NodeID: "m1", DataDir: raftDir},
	}
	res, err := export.Run(context.Background(), opts)
	check(err)

	if res.Refused != 1 {
		t.Errorf("refused = %d, want the duplicate", res.Refused)
	}

	got := map[string]string{}
	sum, err := export.ReadFile(opts.Output, func(r export.Record) error {
		var v struct{ State string }
		_ = json.Unmarshal(r.Data, &v)
		got[string(r.Kind)+":"+r.Key] = v.State
		return nil
	})
	check(err)
	want := map[string]string{
		"job:in-snapshot": "QUEUED", "job:in-log": "QUEUED", "history:long-ago": "COMPLETED",
		"history:stray": "QUEUED", "dead_letter:dead": "", "local_usage:alice": "",
	}
	for key, state := range want {
		if s, ok := got[key]; !ok || s != state {
			t.Errorf("%s = %q (present: %v), want %q", key, s, ok, state)
		}
	}
	if len(got) != len(want) {
		t.Errorf("records = %v, want %v", got, want)
	}
	src := sum.Header.Source
	if src.Kind != export.SourceRaft || src.NodeID != "m1" || src.LastIndex <= src.SnapshotIndex || src.LastTerm == 0 {
		t.Errorf("source = %+v", src)
	}
	warnings := strings.Join(res.Warnings, "\n")
	for _, w := range []string{"1 unfinished job", "1 group"} {
		if !strings.Contains(warnings, w) {
			t.Errorf("warnings %q do not mention %q", warnings, w)
		}
	}
	for i, f := range files {
		data, err := os.ReadFile(f)
		check(err)
		if !bytes.Equal(before[i], data) {
			t.Errorf("%s changed", f)
		}
	}

	opts.Output = filepath.Join(raftDir, "state")
	if _, err := export.Run(context.Background(), opts); err == nil {
		t.Error("writing into the Raft directory was accepted")
	}
}
