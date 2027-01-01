package export

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/deziss/tasch/pkg/workspace"
	bolt "go.etcd.io/bbolt"
)

// newDB builds a stopped master's database and returns its path.
func newDB(t *testing.T, fill func(*store.Store)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tasch.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if fill != nil {
		fill(s)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fullDB(t *testing.T) string {
	return newDB(t, func(s *store.Store) {
		must(t, s.SaveJob(&scheduler.Job{ID: "queued", State: scheduler.StateQueued,
			EnvVars: map[string]string{"TOKEN": "s3cret"}}))
		must(t, s.SaveJob(&scheduler.Job{ID: "done", State: scheduler.StateCompleted, Output: "a\nb"}))
		must(t, s.SaveGroup(&scheduler.JobGroup{GroupID: "g1", JobIDs: []string{"queued"}}))
		must(t, s.SaveFairshare(map[string]float64{"alice": 1.5, "bob": 2}))
		must(t, s.SaveDeadLetter(&scheduler.Job{ID: "dead"}))
		must(t, s.SaveCordons(map[string][]byte{"n1": []byte(`{"reason":"fan"}`)}))
		must(t, s.SaveReservations(map[string][]byte{"r1": []byte(`{"id":"r1","nodes":["n1"]}`)}))
		must(t, s.SaveUserEnv("alice", map[string]string{"KEY": "v"}))
		must(t, s.SaveWorkspace(&workspace.Workspace{ID: "w1"}))
	})
}

func putRaw(t *testing.T, path, bucket, key, value string) {
	t.Helper()
	db, err := bolt.Open(path, 0600, nil)
	must(t, err)
	must(t, db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(bucket)).Put([]byte(key), []byte(value))
	}))
	must(t, db.Close())
}

func options(db, out string) Options {
	return Options{Output: out, StorePath: db, TaschVersion: "test", LockTimeout: 100 * time.Millisecond}
}

func TestExportSingleMaster(t *testing.T) {
	db := fullDB(t)
	before, err := os.ReadFile(db)
	must(t, err)
	out := filepath.Join(t.TempDir(), "state")

	res, err := Run(context.Background(), options(db, out))
	must(t, err)

	got := map[string]json.RawMessage{}
	sum, err := ReadFile(out, func(r Record) error {
		got[string(r.Kind)+":"+r.Key] = r.Data
		return nil
	})
	must(t, err)
	want := []string{"job:queued", "job:done", "group:g1", "usage:alice", "usage:bob",
		"dead_letter:dead", "cordon:n1", "reservation:r1", "user_env:alice"}
	for _, key := range want {
		if _, ok := got[key]; !ok {
			t.Errorf("%s is missing", key)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d records, want %d", len(got), len(want))
	}
	var job scheduler.Job
	must(t, json.Unmarshal(got["job:queued"], &job))
	if job.EnvVars["TOKEN"] != "s3cret" {
		t.Errorf("job = %+v, want its environment kept", job)
	}
	if sum.Header.Source.Kind != SourceSingle || sum.Header.TaschVersion != "test" || sum.Header.CreatedAt.IsZero() {
		t.Errorf("header = %+v", sum.Header)
	}
	if res.Counts[KindJob] != 2 || res.Workspaces != 1 {
		t.Errorf("result = %+v, want 2 jobs and 1 workspace left out", res)
	}

	after, err := os.ReadFile(db)
	must(t, err)
	if !bytes.Equal(before, after) {
		t.Error("the export changed the database")
	}
	if info, err := os.Stat(out); err != nil {
		t.Error(err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Errorf("mode = %v, want 0600: the file holds secrets", info.Mode().Perm())
	}
}

// Fields written by a build this one does not know must not get lost on the way.
func TestExportKeepsUnknownFields(t *testing.T) {
	db := newDB(t, nil)
	putRaw(t, db, "jobs", "j1", `{"id":"j1","from_the_future":7}`)
	out := filepath.Join(t.TempDir(), "state")
	_, err := Run(context.Background(), options(db, out))
	must(t, err)
	_, err = ReadFile(out, func(r Record) error {
		if !strings.Contains(string(r.Data), `"from_the_future":7`) {
			t.Errorf("record = %s", r.Data)
		}
		return nil
	})
	must(t, err)
}

func TestExportStopsAtAnUnreadableRecord(t *testing.T) {
	tests := []struct{ bucket, key, value string }{
		{"jobs", "bad", "{"},
		{"jobs", "bad", `{"id":"someone-else"}`}, // parses, but is not the record the key promises
		{"jobs", "bad", "null"},
		{"groups", "bad", "{"},
		{"dead_letters", "bad", "{"},
		{"cordons", "bad", "null"},
		{"reservations", "bad", "[]"},
		{"workspace_user_env", "bad", "7"},
		{"fairshare", "usage", "{"},
	}
	for _, tc := range tests {
		t.Run(tc.bucket+"="+tc.value, func(t *testing.T) {
			db := fullDB(t)
			putRaw(t, db, tc.bucket, tc.key, tc.value)
			dir := t.TempDir()
			out := filepath.Join(dir, "state")

			_, err := Run(context.Background(), options(db, out))
			if !errors.Is(err, ErrUnreadable) {
				t.Fatalf("err = %v, want ErrUnreadable", err)
			}
			if !strings.Contains(err.Error(), tc.bucket) || !strings.Contains(err.Error(), tc.key) {
				t.Errorf("error %q does not name the record", err)
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}

			opts := options(db, out)
			opts.SkipUnreadable = true
			res, err := Run(context.Background(), opts)
			must(t, err)
			if len(res.Skipped) != 1 || res.Skipped[0].Bucket != tc.bucket || res.Skipped[0].Key != tc.key {
				t.Errorf("skipped = %+v", res.Skipped)
			}
			// Whoever imports the file has to be able to see it as well.
			sum, err := ReadFile(out, nil)
			must(t, err)
			if sum.Counts[KindSkipped] != 1 {
				t.Errorf("counts = %v, want one skipped record", sum.Counts)
			}
		})
	}
}

func TestExportRefusesARunningMaster(t *testing.T) {
	db := fullDB(t)
	s, err := store.Open(db)
	must(t, err)
	defer func() { _ = s.Close() }()
	if _, err := Run(context.Background(), options(db, filepath.Join(t.TempDir(), "state"))); !errors.Is(err, store.ErrInUse) {
		t.Fatalf("err = %v, want ErrInUse", err)
	}
}

func TestExportDoesNotOverwriteUnlessForced(t *testing.T) {
	db := fullDB(t)
	out := filepath.Join(t.TempDir(), "state")
	must(t, os.WriteFile(out, []byte("precious"), 0644))

	if _, err := Run(context.Background(), options(db, out)); !errors.Is(err, os.ErrExist) {
		t.Fatalf("err = %v, want os.ErrExist", err)
	}
	if data, _ := os.ReadFile(out); string(data) != "precious" {
		t.Fatal("the file was overwritten")
	}

	opts := options(db, out)
	opts.Force = true
	_, err := Run(context.Background(), opts)
	must(t, err)
	_, err = ReadFile(out, nil)
	must(t, err)
	if info, err := os.Stat(out); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Errorf("mode = %v (%v), want 0600 and not the mode of the old file", info.Mode(), err)
	}
}

// --force is for replacing an older export. It must not be able to destroy the source.
func TestExportNeverOverwritesItsSource(t *testing.T) {
	db := fullDB(t)
	before, err := os.ReadFile(db)
	must(t, err)
	link := filepath.Join(t.TempDir(), "link")
	must(t, os.Link(db, link))
	for _, out := range []string{db, link} {
		opts := options(db, out)
		opts.Force = true
		if _, err := Run(context.Background(), opts); err == nil {
			t.Errorf("writing to %s was accepted", out)
		}
	}
	after, err := os.ReadFile(db)
	must(t, err)
	if !bytes.Equal(before, after) {
		t.Error("the database was changed")
	}
}

func TestExportInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	if _, err := Run(ctx, options(fullDB(t), filepath.Join(dir, "state"))); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestExportManyJobs(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 100,000 jobs")
	}
	const n = 100_000
	db := newDB(t, nil)
	b, err := bolt.Open(db, 0600, nil)
	must(t, err)
	must(t, b.Update(func(tx *bolt.Tx) error {
		for i := range n {
			id := fmt.Sprintf("job-%06d", i)
			data, err := json.Marshal(scheduler.Job{ID: id, Output: strings.Repeat("x", 1000)})
			if err != nil {
				return err
			}
			if err := tx.Bucket([]byte("jobs")).Put([]byte(id), data); err != nil {
				return err
			}
		}
		return nil
	}))
	must(t, b.Close())

	out := filepath.Join(t.TempDir(), "state")
	var start, end runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&start)
	_, err = Run(context.Background(), options(db, out))
	must(t, err)
	runtime.GC()
	runtime.ReadMemStats(&end)
	// The records are about 150 MB; the heap obtained from the system shows whether they were
	// all held at once.
	if grown := int64(end.HeapSys) - int64(start.HeapSys); grown > 64<<20 {
		t.Errorf("the heap grew by %d MB", grown>>20)
	}
	sum, err := ReadFile(out, nil)
	must(t, err)
	if sum.Counts[KindJob] != n {
		t.Errorf("jobs = %d, want %d", sum.Counts[KindJob], n)
	}
}
