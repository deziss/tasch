package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
	bolt "go.etcd.io/bbolt"
)

var h0 = time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

func finished(id, state string, end time.Duration) *scheduler.Job {
	return &scheduler.Job{ID: id, State: state, Command: "run", SubmitTime: h0.Add(end - time.Minute), EndTime: h0.Add(end)}
}

func openHistory(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func saveJobs(t *testing.T, s *Store, jobs ...*scheduler.Job) {
	t.Helper()
	c := newChanges()
	for _, j := range jobs {
		c.Jobs[j.ID] = j
	}
	if err := s.SaveChanges(c); err != nil {
		t.Fatal(err)
	}
}

// wantHistory checks the rows, oldest first, as "ID STATE", and that the two buckets agree.
func wantHistory(t *testing.T, s *Store, since time.Time, want ...string) {
	t.Helper()
	rows, err := s.LoadHistory(since)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.ID+" "+r.State)
	}
	if !slices.Equal(got, want) {
		t.Errorf("history is %v, want %v", got, want)
	}
	_ = s.db.View(func(tx *bolt.Tx) error {
		if a, b := tx.Bucket(bucketHistory).Stats().KeyN, tx.Bucket(bucketHistoryKeys).Stats().KeyN; a != b {
			t.Errorf("%d rows but %d keys", a, b)
		}
		return nil
	})
}

func TestAFinishedJobEntersTheHistoryWithItsRecord(t *testing.T) {
	s := openHistory(t)
	saveJobs(t, s, finished("b", "FAILED", 2*time.Hour), finished("a", "COMPLETED", time.Hour),
		&scheduler.Job{ID: "q", State: "QUEUED"}, &scheduler.Job{ID: "r", State: "RUNNING"})
	wantHistory(t, s, time.Time{}, "a COMPLETED", "b FAILED")
	wantHistory(t, s, h0.Add(2*time.Hour), "b FAILED")
	wantHistory(t, s, h0.Add(2*time.Hour+time.Second))
}

// A job that was given up as lost may still be running, and its worker then claims it.
func TestAJobHasOneHistoryRowHoweverOftenItFinishes(t *testing.T) {
	s := openHistory(t)
	saveJobs(t, s, finished("a", "FAILED", time.Hour))
	saveJobs(t, s, &scheduler.Job{ID: "a", State: "RUNNING"})
	wantHistory(t, s, time.Time{})
	saveJobs(t, s, finished("a", "FAILED", time.Hour))
	saveJobs(t, s, finished("a", "COMPLETED", 3*time.Hour))
	wantHistory(t, s, time.Time{}, "a COMPLETED")
}

// dropHistory leaves the database as v0.11.2 would have written it.
func dropHistory(t *testing.T, s *Store) {
	t.Helper()
	if err := s.db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketHistory, bucketHistoryKeys} {
			if err := tx.DeleteBucket(b); err != nil {
				return err
			}
			if _, err := tx.CreateBucket(b); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func loadJobs(t *testing.T, s *Store) []*scheduler.Job {
	t.Helper()
	jobs, err := s.LoadJobs()
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

func TestTheFirstStartBuildsTheHistory(t *testing.T) {
	s := openHistory(t)
	saveJobs(t, s, finished("old", "FAILED", -time.Hour), finished("a", "COMPLETED", time.Hour),
		&scheduler.Job{ID: "q", State: "QUEUED"}, &scheduler.Job{ID: "odd", State: "FAILED", SubmitTime: h0.Add(time.Minute)})
	dropHistory(t, s)
	for range 2 { // the second time there is nothing to do
		if err := s.SyncHistory(loadJobs(t, s), h0); err != nil {
			t.Fatal(err)
		}
		wantHistory(t, s, time.Time{}, "odd FAILED", "a COMPLETED")
	}
}

func TestACrashWhileTheHistoryIsBuilt(t *testing.T) {
	s := openHistory(t)
	var jobs []*scheduler.Job
	var want []string
	for i := range 2*historyBatch + 10 {
		j := finished(fmt.Sprintf("j%05d", i), "COMPLETED", time.Duration(i)*time.Second)
		jobs, want = append(jobs, j), append(want, j.ID+" COMPLETED")
	}
	saveJobs(t, s, jobs...)
	dropHistory(t, s)

	crash := errors.New("crash")
	batches := 0
	s.beforeHistoryBatch = func() error {
		if batches++; batches == 2 {
			return crash
		}
		return nil
	}
	if err := s.SyncHistory(loadJobs(t, s), h0); !errors.Is(err, crash) {
		t.Fatalf("got %v", err)
	}
	if rows, _ := s.LoadHistory(time.Time{}); len(rows) != historyBatch {
		t.Fatalf("%d rows before the crash, want one batch", len(rows))
	}
	s.beforeHistoryBatch = nil
	if err := s.SyncHistory(loadJobs(t, s), h0); err != nil {
		t.Fatal(err)
	}
	wantHistory(t, s, time.Time{}, want...)
}

// After a downgrade, v0.11.2 changes jobs without touching the history.
func TestTheHistoryCatchesUpAfterADowngrade(t *testing.T) {
	s := openHistory(t)
	saveJobs(t, s, finished("again", "FAILED", time.Hour), finished("claimed", "FAILED", time.Hour), finished("same", "FAILED", time.Hour))
	for _, j := range []*scheduler.Job{finished("again", "COMPLETED", 2*time.Hour), finished("new", "FAILED", 3*time.Hour), {ID: "claimed", State: "RUNNING"}} {
		if err := s.SaveJob(j); err != nil { // writes the record only, as v0.11.2 does
			t.Fatal(err)
		}
	}
	if err := s.SyncHistory(loadJobs(t, s), h0); err != nil {
		t.Fatal(err)
	}
	wantHistory(t, s, time.Time{}, "same FAILED", "again COMPLETED", "new FAILED")
}

func TestPruneHistoryKeepsTheJobRecords(t *testing.T) {
	s := openHistory(t)
	var jobs []*scheduler.Job
	for i := range historyBatch + 5 {
		jobs = append(jobs, finished(fmt.Sprintf("j%05d", i), "FAILED", time.Duration(i)*time.Second))
	}
	saveJobs(t, s, jobs...)
	n, err := s.PruneHistory(h0.Add((historyBatch + 3) * time.Second))
	if err != nil || n != historyBatch+3 {
		t.Errorf("pruned %d, %v", n, err)
	}
	wantHistory(t, s, time.Time{}, fmt.Sprintf("j%05d FAILED", historyBatch+3), fmt.Sprintf("j%05d FAILED", historyBatch+4))
	if got := loadJobs(t, s); len(got) != len(jobs) {
		t.Errorf("%d job records are left of %d", len(got), len(jobs))
	}
}

func BenchmarkFirstHistory(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "t.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var jobs []*scheduler.Job
	for i := range 100_000 {
		j := finished(fmt.Sprintf("%016x", uint64(i)*0x9E3779B97F4A7C15), "COMPLETED", time.Duration(i)*time.Second)
		j.Command, j.User = "python train.py --config configs/model.yaml --epochs 100 --learning-rate 0.0003", "user"
		jobs = append(jobs, j)
	}
	for i := 0; i < b.N; i++ {
		if err := s.SyncHistory(jobs, h0); err != nil {
			b.Fatal(err)
		}
		start := time.Now()
		if rows, err := s.LoadHistory(h0); err != nil || len(rows) != len(jobs) {
			b.Fatal(len(rows), err)
		}
		b.ReportMetric(float64(time.Since(start).Milliseconds()), "ms/load")
	}
}
