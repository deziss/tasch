package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
	bolt "go.etcd.io/bbolt"
)

// Changes is a set of records to save in one transaction, keyed by ID.
type Changes struct {
	Jobs        map[string]*scheduler.Job
	Groups      map[string]*scheduler.JobGroup
	DeadLetters map[string]*scheduler.Job
}

func newChanges() *Changes {
	return &Changes{
		Jobs:        make(map[string]*scheduler.Job),
		Groups:      make(map[string]*scheduler.JobGroup),
		DeadLetters: make(map[string]*scheduler.Job),
	}
}

func (c *Changes) len() int { return len(c.Jobs) + len(c.Groups) + len(c.DeadLetters) }

// addOlder takes back records from a save that failed, except those that have changed since.
func (c *Changes) addOlder(old *Changes) {
	for id, j := range old.Jobs {
		if _, newer := c.Jobs[id]; !newer {
			c.Jobs[id] = j
		}
	}
	for id, g := range old.Groups {
		if _, newer := c.Groups[id]; !newer {
			c.Groups[id] = g
		}
	}
	for id, j := range old.DeadLetters {
		if _, newer := c.DeadLetters[id]; !newer {
			c.DeadLetters[id] = j
		}
	}
}

// SaveChanges writes all the records, or none of them.
func (s *Store) SaveChanges(c *Changes) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		put := func(bucket []byte, id string, record any) error {
			data, err := json.Marshal(record)
			if err != nil {
				return fmt.Errorf("encode %s %q: %w", bucket, id, err)
			}
			if err := tx.Bucket(bucket).Put([]byte(id), data); err != nil {
				return fmt.Errorf("save %s %q: %w", bucket, id, err)
			}
			return nil
		}
		for id, j := range c.Jobs {
			if err := put(bucketJobs, id, j); err != nil {
				return err
			}
			if err := putHistory(tx, j); err != nil {
				return fmt.Errorf("save the history of job %q: %w", id, err)
			}
		}
		for id, g := range c.Groups {
			if err := put(bucketGroups, id, g); err != nil {
				return err
			}
		}
		for id, j := range c.DeadLetters {
			if err := put(bucketDeadLetters, id, j); err != nil {
				return err
			}
		}
		return nil
	})
}

// ErrWriterClosed is returned for changes that arrive while the master is shutting down.
var ErrWriterClosed = errors.New("the master is shutting down")

const writerRetryDelay = time.Second

// stallAfter is how long one save may take before the disk counts as failing. A disk that hangs
// returns no error, and nobody should have to wait for one.
const stallAfter = 5 * time.Second

// Writer saves scheduler changes, and tells callers when theirs are on disk.
//
// Changes used to go through a queue that nobody waited for, so a crash lost up to a thousand jobs
// whose clients had been told they were accepted, and a full disk lost all of them. Now a change is
// recorded with Job, Group or DeadLetter, which never block, and Saved waits for the disk.
//
// Everything that is waiting goes into one transaction, so many clients share the cost of one disk
// write, and only the latest state of each record is written.
type Writer struct {
	save       func(*Changes) error
	retryDelay time.Duration
	stallAfter time.Duration

	// together is held for reading during a change of several steps, and for writing while the
	// pending set is taken, so that such a change is never split over two transactions.
	together sync.RWMutex

	mu      sync.Mutex
	pending *Changes
	writing *Changes  // being saved now, nil otherwise
	started time.Time // when that save began
	marked  uint64    // number of the latest change
	saved   uint64    // every change up to this number is on disk
	err     error     // why the last save failed, nil if it worked
	waiters []waiter
	closed  bool

	wake    chan struct{}
	stop    chan struct{}
	stopped chan struct{}
}

type waiter struct {
	change uint64
	result chan error
}

// NewWriter starts a writer that saves through the given function.
func NewWriter(save func(*Changes) error) *Writer {
	w := &Writer{
		save: save, retryDelay: writerRetryDelay, stallAfter: stallAfter, pending: newChanges(),
		wake: make(chan struct{}, 1), stop: make(chan struct{}), stopped: make(chan struct{}),
	}
	go w.run()
	return w
}

// Job records a job's new state. The writer keeps the pointer, so pass a copy.
func (w *Writer) Job(j *scheduler.Job) { w.record(func(c *Changes) { c.Jobs[j.ID] = j }) }

// Group records a group's new state. The writer keeps the pointer, so pass a copy.
func (w *Writer) Group(g *scheduler.JobGroup) {
	w.record(func(c *Changes) { c.Groups[g.GroupID] = g })
}

// DeadLetter records a job that has used up its retries.
func (w *Writer) DeadLetter(j *scheduler.Job) { w.record(func(c *Changes) { c.DeadLetters[j.ID] = j }) }

func (w *Writer) record(change func(*Changes)) {
	w.mu.Lock()
	w.marked++
	change(w.pending)
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default: // already woken
	}
}

// Together makes the changes recorded until the returned function is called part of one transaction.
// Do not call Saved or Together again before that: both would wait for it, for ever.
func (w *Writer) Together() func() {
	w.together.RLock()
	return w.together.RUnlock
}

// Saved waits until every change recorded before the call is on disk.
//
// An error means the outcome is unknown, not that the change is undone: the writer keeps trying, so
// it may still be saved later.
func (w *Writer) Saved(ctx context.Context) error {
	w.mu.Lock()
	return w.waitLocked(ctx)
}

// JobSaved is Saved for a caller that depends on one job only. It returns at once if that job has no
// unsaved change.
func (w *Writer) JobSaved(ctx context.Context, id string) error {
	w.mu.Lock()
	_, unsaved := w.pending.Jobs[id]
	if !unsaved && w.writing != nil {
		_, unsaved = w.writing.Jobs[id]
	}
	if !unsaved {
		w.mu.Unlock()
		return nil
	}
	return w.waitLocked(ctx)
}

// waitLocked is entered with w.mu held and releases it.
func (w *Writer) waitLocked(ctx context.Context) error {
	if w.saved >= w.marked {
		w.mu.Unlock()
		return nil
	}
	if w.closed {
		w.mu.Unlock()
		return ErrWriterClosed
	}
	me := waiter{change: w.marked, result: make(chan error, 1)}
	w.waiters = append(w.waiters, me)
	w.mu.Unlock()

	select {
	case err := <-me.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Err returns why saving fails at the moment, or nil. A save that hangs counts as failing.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil && w.writing != nil {
		if took := time.Since(w.started); took > w.stallAfter {
			return fmt.Errorf("the disk has not responded for %s", took.Round(time.Second))
		}
	}
	return w.err
}

// Pending returns how many records are waiting to be saved.
func (w *Writer) Pending() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.pending.len()
	if w.writing != nil {
		n += w.writing.len()
	}
	return n
}

// Close saves what is left and stops the writer. It returns the error if that failed.
func (w *Writer) Close() error {
	w.mu.Lock()
	first := !w.closed
	w.closed = true
	w.mu.Unlock()
	if first {
		close(w.stop)
	}
	<-w.stopped
	return w.Err()
}

func (w *Writer) run() {
	defer close(w.stopped)
	for {
		select {
		case <-w.wake:
		case <-w.stop:
			w.flush()
			w.release(ErrWriterClosed)
			return
		}
		// After a failure, try again on a timer: new changes must not turn it into a busy loop.
		for !w.flush() {
			select {
			case <-time.After(w.retryDelay):
			case <-w.stop:
				w.flush()
				w.release(ErrWriterClosed)
				return
			}
		}
	}
}

// flush saves everything pending in one transaction and reports whether that worked.
func (w *Writer) flush() bool {
	w.together.Lock()
	w.mu.Lock()
	batch, upTo := w.pending, w.marked
	if batch.len() == 0 {
		w.mu.Unlock()
		w.together.Unlock()
		return true
	}
	w.pending, w.writing, w.started = newChanges(), batch, time.Now()
	w.mu.Unlock()
	w.together.Unlock()

	err := w.save(batch)

	w.mu.Lock()
	defer w.mu.Unlock()
	w.writing, w.err = nil, err
	if err != nil {
		w.pending.addOlder(batch)
	} else {
		w.saved = upTo
	}
	rest := w.waiters[:0]
	for _, waiting := range w.waiters {
		if waiting.change <= upTo {
			waiting.result <- err
		} else {
			rest = append(rest, waiting)
		}
	}
	clear(w.waiters[len(rest):])
	w.waiters = rest
	return err == nil
}

// release answers everyone still waiting when the writer stops.
func (w *Writer) release(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, waiting := range w.waiters {
		waiting.result <- err
	}
	w.waiters = nil
}
