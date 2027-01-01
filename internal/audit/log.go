package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Message is one saved record, or one anchor, as handed to a sink.
type Message struct {
	Entry  Entry  // for an anchor only Seq and Time are set
	Hash   string // of the record, or of the head being anchored
	Line   []byte // the JSON line without its newline; for an anchor, a Head
	Anchor bool
}

// Sink receives records after they are on disk, in order. It is deliberately small, so that an
// OpenTelemetry sink can be added with the tracing work.
type Sink interface {
	// Send must not block, and must not change Line, which other sinks share.
	Send(Message)
	// Close sends what it can before ctx ends. It may be called more than once.
	Close(ctx context.Context) error
}

// Options configures a Logger. Only Path is needed.
type Options struct {
	Path string

	// MaxBytes starts a new file before this size is passed. 0 means 100 MiB, negative never.
	MaxBytes int64
	// MaxAge starts a new file when the current one's first record is this old. 0 never.
	MaxAge time.Duration
	// MaxFiles keeps at most this many rotated files. 0 keeps all.
	MaxFiles int
	// Retain removes rotated files whose last record is older. 0 keeps them forever.
	Retain time.Duration

	Sinks []Sink

	// AnchorEvery sends the latest hash to AnchorSinks this often, and at Open and Close.
	AnchorEvery time.Duration
	AnchorSinks []Sink

	// OnError is told of every failure to save or rotate. It runs on the writing goroutine and
	// must not call back into the Logger.
	OnError func(error)

	FS  FS               // nil means the operating system
	Now func() time.Time // nil means time.Now
}

// Stats counts what the Logger has done.
type Stats struct {
	Written uint64
	Failed  uint64 // events that could not be saved
}

var (
	// ErrClosed means the Logger was closed.
	ErrClosed = errors.New("audit log is closed")
	// ErrCorrupt means the end of the log does not match its hashes, which no crash explains.
	ErrCorrupt = errors.New("audit log was altered: run Verify, then move the file aside")
)

// Logger appends records to the log. It is safe for concurrent use. Only one process may write a
// given path.
//
// One goroutine does all the writing: calls that arrive while it is syncing are written together
// and share the next sync, so throughput grows with the number of callers.
type Logger struct {
	o    Options
	wake chan struct{}
	done chan struct{} // closed when the writing goroutine has returned

	mu      sync.Mutex
	pending []request
	closed  bool
	head    Head
	stats   Stats

	w writer // owned by the writing goroutine
}

type request struct {
	event Event
	done  chan error // buffered
}

// Open opens or creates the log. An incomplete line left by a crash is kept, and a recovery record
// naming it is written after it. Open fails with ErrCorrupt if the log ends in a complete line
// that does not match its hash.
func Open(o Options) (*Logger, error) {
	if o.Path == "" {
		return nil, errors.New("audit log: no path")
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = 100 << 20
	}
	if o.FS == nil {
		o.FS = osFS{}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	l := &Logger{o: o, wake: make(chan struct{}, 1), done: make(chan struct{})}
	l.w = writer{o: &l.o}
	if err := o.FS.MkdirAll(filepath.Dir(o.Path), 0o700); err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	if err := l.w.scan(); err != nil {
		return nil, err
	}
	// Not fatal: a full disk now is reported again by the first Record.
	msgs, err := l.w.commitPending()
	if err != nil {
		l.report(err)
	}
	l.publish(msgs)
	l.prune()
	go l.run()
	return l, nil
}

// Record saves an event and returns once it is synced to disk. In Required mode it returns an
// error if that failed, and the caller should refuse the action. In BestEffort mode it returns
// nil; the failure is counted and passed to OnError.
//
// If ctx ends first, the record may still be written.
func (l *Logger) Record(ctx context.Context, mode Mode, e Event) error {
	err := l.record(ctx, e.clean())
	if mode == BestEffort {
		return nil
	}
	return err
}

func (l *Logger) record(ctx context.Context, e Event) error {
	r := request{event: e, done: make(chan error, 1)}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ErrClosed
	}
	l.pending = append(l.pending, r)
	l.mu.Unlock()
	l.signal()
	select {
	case err := <-r.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Logger) signal() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Head returns the newest saved record. The zero Seq means the log is empty.
func (l *Logger) Head() Head {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.head
}

// Stats returns the counters.
func (l *Logger) Stats() Stats {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stats
}

// Close saves what is waiting and closes the sinks.
func (l *Logger) Close(ctx context.Context) error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.signal()
	select {
	case <-l.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	var errs []error
	for _, s := range append(slices.Clone(l.o.Sinks), l.o.AnchorSinks...) {
		errs = append(errs, s.Close(ctx))
	}
	return errors.Join(errs...)
}

func (l *Logger) run() {
	defer close(l.done)
	var tick <-chan time.Time
	if l.o.AnchorEvery > 0 && len(l.o.AnchorSinks) > 0 {
		t := time.NewTicker(l.o.AnchorEvery)
		defer t.Stop()
		tick = t.C
	}
	l.anchor()
	for {
		select {
		case <-tick:
			l.anchor()
			continue
		case <-l.wake:
		}
		l.mu.Lock()
		batch, closed := l.pending, l.closed
		l.pending = nil
		l.mu.Unlock()
		l.write(batch)
		if closed {
			// Nothing is appended once closed is set, so that was the last batch.
			l.anchor()
			if l.w.f != nil {
				if err := l.w.f.Close(); err != nil {
					l.report(err)
				}
			}
			return
		}
	}
}

// write saves a batch, starting new files where the limits are reached.
func (l *Logger) write(batch []request) {
	rotationFailed, rotated := false, false
	var replies []func()
	for len(batch) > 0 {
		n, msgs, rotate, err := l.w.commit(batch, !rotationFailed)
		if rotate {
			if err := l.w.rotate(); err != nil {
				rotationFailed = true // keep writing to the current file
				l.report(err)
			} else {
				rotated = true
			}
			continue
		}
		if err != nil {
			l.report(err)
		}
		l.publish(msgs)
		l.mu.Lock()
		if err != nil {
			l.stats.Failed += uint64(n)
		} else {
			l.stats.Written += uint64(n)
		}
		l.mu.Unlock()
		for _, r := range batch[:n] {
			replies = append(replies, func() { r.done <- err })
		}
		batch = batch[n:]
	}
	// Only now: a record of removal written straight after rotating would fill the new file and
	// force another rotation, without end if the size limit is small.
	if rotated {
		l.prune()
	}
	for _, reply := range replies {
		reply()
	}
}

// publish updates the head and hands saved records to the sinks.
func (l *Logger) publish(msgs []Message) {
	l.mu.Lock()
	l.head = l.w.head
	l.mu.Unlock()
	for _, m := range msgs {
		for _, s := range l.o.Sinks {
			s.Send(m)
		}
	}
}

func (l *Logger) anchor() {
	head := l.w.head
	if head.Seq == 0 {
		return
	}
	head.Time = l.o.Now().UTC()
	line, err := json.Marshal(head)
	if err != nil {
		l.report(err)
		return
	}
	for _, s := range l.o.AnchorSinks {
		s.Send(Message{Entry: Entry{Seq: head.Seq, Time: head.Time}, Hash: head.Hash, Line: line, Anchor: true})
	}
}

// prune applies retention, oldest file first. The record of a removal is on disk before the file
// goes, so a crash in between cannot leave an unexplained gap.
func (l *Logger) prune() {
	for {
		name, p, err := l.w.expired()
		if err == nil && p == nil {
			return
		}
		if err == nil {
			var msgs []Message
			msgs, err = l.w.commitMeta(Entry{Pruned: p})
			l.publish(msgs)
		}
		if err == nil {
			err = l.o.FS.Remove(name)
		}
		if err == nil {
			err = l.o.FS.SyncDir(filepath.Dir(l.o.Path))
		}
		if err != nil {
			l.report(fmt.Errorf("audit log retention: %w", err))
			return
		}
	}
}

func (l *Logger) report(err error) {
	if l.o.OnError != nil {
		l.o.OnError(err)
	}
}
