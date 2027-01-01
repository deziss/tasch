package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
)

// fakeDisk stands in for the database: it can be held, made to fail, and inspected.
type fakeDisk struct {
	mu     sync.Mutex
	err    error
	gate   chan struct{} // when set, each save waits for one receive
	saves  atomic.Int64
	states map[string]string
	groups map[string]string
	dead   map[string]bool
	batch  []int // jobs per save
}

func newFakeDisk() *fakeDisk {
	return &fakeDisk{states: map[string]string{}, groups: map[string]string{}, dead: map[string]bool{}}
}

func (d *fakeDisk) save(c *Changes) error {
	d.saves.Add(1)
	d.mu.Lock()
	gate := d.gate
	d.mu.Unlock()
	if gate != nil {
		<-gate
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return d.err
	}
	for id, j := range c.Jobs {
		d.states[id] = j.State
	}
	for id, g := range c.Groups {
		d.groups[id] = g.State
	}
	for id := range c.DeadLetters {
		d.dead[id] = true
	}
	d.batch = append(d.batch, len(c.Jobs))
	return nil
}

func (d *fakeDisk) fail(err error) {
	d.mu.Lock()
	d.err = err
	d.mu.Unlock()
}

func (d *fakeDisk) state(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.states[id]
}

func testWriter(t *testing.T, d *fakeDisk) *Writer {
	t.Helper()
	w := NewWriter(d.save)
	w.retryDelay = 5 * time.Millisecond
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func job(id, state string) *scheduler.Job { return &scheduler.Job{ID: id, State: state} }

func short(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestSavedWaitsForTheDisk(t *testing.T) {
	d := newFakeDisk()
	d.gate = make(chan struct{})
	w := testWriter(t, d)

	w.Job(job("a", "QUEUED"))
	if err := w.Saved(short(t, 50*time.Millisecond)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Saved returned %v while the write was still in progress", err)
	}
	d.gate <- struct{}{}
	if err := w.Saved(short(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := d.state("a"); got != "QUEUED" {
		t.Fatalf("on disk: %q", got)
	}
}

func TestSavedWithNothingPendingDoesNotWrite(t *testing.T) {
	d := newFakeDisk()
	w := testWriter(t, d)
	if err := w.Saved(short(t, time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := d.saves.Load(); n != 0 {
		t.Fatalf("%d writes for no changes", n)
	}
}

// Many clients must share a disk write, or a slow disk allows only a few submissions a second.
func TestConcurrentChangesShareOneWrite(t *testing.T) {
	d := newFakeDisk()
	d.gate = make(chan struct{})
	w := testWriter(t, d)

	w.Job(job("first", "QUEUED"))
	waitFor(t, func() bool { return d.saves.Load() == 1 })

	const n = 100
	errs := make(chan error, n)
	var marked sync.WaitGroup
	for i := range n {
		marked.Add(1)
		go func() {
			w.Job(job(fmt.Sprint(i), "QUEUED"))
			marked.Done()
			errs <- w.Saved(short(t, 5*time.Second))
		}()
	}
	marked.Wait()
	d.gate <- struct{}{}
	d.gate <- struct{}{}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := d.saves.Load(); got != 2 {
		t.Fatalf("%d writes, want 2", got)
	}
}

func TestOnlyTheLatestStateIsWritten(t *testing.T) {
	d := newFakeDisk()
	d.gate = make(chan struct{}, 2)
	w := testWriter(t, d)

	w.Job(job("a", "QUEUED"))
	waitFor(t, func() bool { return d.saves.Load() == 1 })
	w.Job(job("a", "RUNNING"))
	w.Job(job("a", "COMPLETED"))
	d.gate <- struct{}{}
	d.gate <- struct{}{}
	if err := w.Saved(short(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := d.state("a"); got != "COMPLETED" {
		t.Fatalf("on disk: %q", got)
	}
}

func TestAFailedSaveIsReportedAndRetried(t *testing.T) {
	d := newFakeDisk()
	full := errors.New("disk full")
	d.fail(full)
	w := testWriter(t, d)

	w.Job(job("a", "QUEUED"))
	if err := w.Saved(short(t, 5*time.Second)); !errors.Is(err, full) {
		t.Fatalf("Saved returned %v, want the disk error", err)
	}
	if err := w.Err(); !errors.Is(err, full) {
		t.Fatalf("Err returned %v while saves fail", err)
	}
	// A caller asking again must not be told it is saved.
	if err := w.Saved(short(t, 5*time.Second)); !errors.Is(err, full) {
		t.Fatalf("second Saved returned %v", err)
	}

	d.fail(nil)
	waitFor(t, func() bool { return w.Err() == nil })
	if err := w.Saved(short(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := d.state("a"); got != "QUEUED" {
		t.Fatalf("on disk after recovery: %q", got)
	}
}

// The retry after a failure must not bring back a state that has since been replaced.
func TestRetryKeepsTheNewerState(t *testing.T) {
	d := newFakeDisk()
	d.gate = make(chan struct{})
	d.fail(errors.New("io error"))
	w := testWriter(t, d)

	w.Job(job("a", "QUEUED"))
	waitFor(t, func() bool { return d.saves.Load() == 1 })
	w.Job(job("a", "CANCELLED")) // while the first write is failing
	d.gate <- struct{}{}
	waitFor(t, func() bool { return w.Err() != nil })
	d.fail(nil)
	d.gate <- struct{}{}
	if err := w.Saved(short(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := d.state("a"); got != "CANCELLED" {
		t.Fatalf("on disk: %q", got)
	}
}

func TestChangesMadeTogetherAreWrittenTogether(t *testing.T) {
	d := newFakeDisk()
	w := testWriter(t, d)

	done := w.Together()
	w.Job(job("rank0", "QUEUED"))
	time.Sleep(20 * time.Millisecond) // long enough for an eager writer to take half of it
	if d.saves.Load() != 0 {
		t.Fatal("wrote while a multi-step change was in progress")
	}
	w.Job(job("rank1", "QUEUED"))
	w.Group(&scheduler.JobGroup{GroupID: "g", State: "PENDING"})
	w.DeadLetter(job("dead", "FAILED"))
	done()
	if err := w.Saved(short(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if d.saves.Load() != 1 || d.state("rank1") != "QUEUED" || d.groups["g"] != "PENDING" || !d.dead["dead"] {
		t.Fatalf("saves=%d states=%v groups=%v dead=%v", d.saves.Load(), d.states, d.groups, d.dead)
	}
}

func TestJobSavedOnlyWaitsForThatJob(t *testing.T) {
	d := newFakeDisk()
	d.gate = make(chan struct{})
	w := testWriter(t, d)
	w.Job(job("a", "QUEUED"))

	if err := w.JobSaved(short(t, time.Second), "other"); err != nil {
		t.Fatalf("a job with nothing unsaved had to wait: %v", err)
	}
	if err := w.JobSaved(short(t, 50*time.Millisecond), "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("JobSaved returned %v for an unsaved job", err)
	}
	close(d.gate)
	if err := w.JobSaved(short(t, 5*time.Second), "a"); err != nil {
		t.Fatal(err)
	}
}

func TestCloseWritesWhatIsLeft(t *testing.T) {
	d := newFakeDisk()
	w := NewWriter(d.save)
	w.Job(job("a", "QUEUED"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := d.state("a"); got != "QUEUED" {
		t.Fatalf("on disk: %q", got)
	}
	w.Job(job("late", "QUEUED")) // must not panic
	if err := w.Saved(short(t, time.Second)); err == nil {
		t.Fatal("a change after Close was reported as saved")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestSaveChangesIsOneTransaction(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	c := &Changes{
		Jobs:        map[string]*scheduler.Job{"a": job("a", "QUEUED"), "": job("", "QUEUED")}, // bbolt rejects an empty key
		Groups:      map[string]*scheduler.JobGroup{"g": {GroupID: "g"}},
		DeadLetters: map[string]*scheduler.Job{"a": job("a", "FAILED")},
	}
	if err := s.SaveChanges(c); err == nil {
		t.Fatal("expected the invalid record to fail the save")
	}
	if jobs, _ := s.LoadJobs(); len(jobs) != 0 {
		t.Fatalf("%d jobs left behind by a failed save", len(jobs))
	}
	delete(c.Jobs, "")
	if err := s.SaveChanges(c); err != nil {
		t.Fatal(err)
	}
	groups, _ := s.LoadGroups()
	dead, _ := s.LoadDeadLetters()
	if _, err := s.GetJob("a"); err != nil || len(groups) != 1 || len(dead) != 1 {
		t.Fatalf("job err=%v groups=%d dead=%d", err, len(groups), len(dead))
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestASaveThatHangsCountsAsFailing(t *testing.T) {
	d := newFakeDisk()
	d.gate = make(chan struct{})
	w := testWriter(t, d)
	w.mu.Lock()
	w.stallAfter = 50 * time.Millisecond
	w.mu.Unlock()
	w.Job(job("a", scheduler.StateQueued))
	if err := w.Err(); err != nil {
		t.Fatalf("failing at once: %v", err)
	}
	waitFor(t, func() bool { return w.Err() != nil })
	close(d.gate)
	waitFor(t, func() bool { return w.Err() == nil })
}
