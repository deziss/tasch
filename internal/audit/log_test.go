package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"
)

var ctx = context.Background()

func open(t testing.TB, o Options) *Logger {
	t.Helper()
	l, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close(ctx) })
	return l
}

func logPath(t testing.TB) string { return filepath.Join(t.TempDir(), "sub", "audit.log") }

func ev(i int) Event {
	return Event{Actor: "ada", Role: "admin", AuthMethod: "token", Source: "10.0.0.1:5000",
		Action: "job.cancel", Result: ResultOK, RequestID: fmt.Sprintf("r-%04d", i), Targets: []Target{{"job", "j1"}}}
}

func record(t testing.TB, l *Logger, n int) {
	t.Helper()
	for i := range n {
		if err := l.Record(ctx, Required, ev(i)); err != nil {
			t.Fatal(err)
		}
	}
}

func verify(t testing.TB, path string, anchors ...Head) Report {
	t.Helper()
	rep, err := VerifyFiles(path, VerifyOptions{Anchors: anchors})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func read(t testing.TB, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func write(t testing.TB, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func rotated(t testing.TB, path string) []string {
	t.Helper()
	m, err := filepath.Glob(path + ".*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

type memSink struct {
	mu   sync.Mutex
	msgs []Message
}

func (s *memSink) Send(m Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, m)
}
func (s *memSink) Close(context.Context) error { return nil }
func (s *memSink) all() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.msgs...)
}

func TestRecordAndReopen(t *testing.T) {
	path := logPath(t)
	sink := &memSink{}
	ffs := &faultFS{}
	l := open(t, Options{Path: path, Sinks: []Sink{sink}, FS: ffs})
	record(t, l, 3)
	ffs.set(func(f *faultFS) {
		if f.dirty || f.syncs < 3 {
			t.Errorf("Record returned before syncing: dirty=%v syncs=%d", f.dirty, f.syncs)
		}
	})
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v %v", fi.Mode(), err)
		}
	}
	head := l.Head()
	if err := l.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.Record(ctx, Required, ev(0)); !errors.Is(err, ErrClosed) {
		t.Fatalf("record after close: %v", err)
	}
	if err := l.Record(ctx, BestEffort, ev(0)); err != nil {
		t.Fatalf("best effort after close: %v", err)
	}

	l = open(t, Options{Path: path})
	if l.Head() != head {
		t.Fatalf("head after reopen %+v, want %+v", l.Head(), head)
	}
	record(t, l, 2)
	rep := verify(t, path, head, l.Head())
	if rep.Records != 5 || len(rep.Recovered) != 0 {
		t.Fatalf("%+v", rep)
	}
	msgs := sink.all()
	if len(msgs) != 3 || msgs[2].Entry.Seq != 3 || msgs[2].Hash != head.Hash ||
		!bytes.Contains(read(t, path), append(msgs[2].Line, '\n')) {
		t.Fatalf("sink got %d messages", len(msgs))
	}
}

func TestExistingFileIsMadePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes")
	}
	path := logPath(t)
	open(t, Options{Path: path}).Close(ctx)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	open(t, Options{Path: path})
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
}

func TestConcurrentRecords(t *testing.T) {
	path := logPath(t)
	sink := &memSink{}
	l := open(t, Options{Path: path, Sinks: []Sink{sink}, MaxBytes: 4000})
	var wg sync.WaitGroup
	for g := range 20 {
		wg.Go(func() {
			for i := range 25 {
				if err := l.Record(ctx, Mode(i%2), ev(g*100+i)); err != nil {
					t.Error(err)
				}
				_ = l.Head()
				_ = l.Stats()
			}
		})
	}
	wg.Wait()
	if rep := verify(t, path, l.Head()); rep.Records != 500 {
		t.Fatalf("%+v", rep)
	}
	for i, m := range sink.all() {
		if m.Entry.Seq != uint64(i+1) {
			t.Fatalf("sink message %d has seq %d", i, m.Entry.Seq)
		}
	}
	if s := l.Stats(); s.Written != 500 || s.Failed != 0 {
		t.Fatalf("%+v", s)
	}
}

// crash leaves the last line of path half written.
func crash(t *testing.T, path string) []byte {
	t.Helper()
	b := read(t, path)
	cut := bytes.LastIndexByte(b[:len(b)-1], '\n') + 1
	torn := b[cut : cut+30]
	write(t, path, b[:cut+30])
	return torn
}

func TestCrashMidLine(t *testing.T) {
	path := logPath(t)
	l := open(t, Options{Path: path})
	record(t, l, 3)
	l.Close(ctx)
	torn := crash(t, path)

	l = open(t, Options{Path: path})
	if l.Head().Seq != 3 {
		t.Fatalf("the recovery record is written at Open; head %+v", l.Head())
	}
	record(t, l, 1)
	rep := verify(t, path, l.Head())
	if rep.Records != 4 || len(rep.Recovered) != 1 || rep.Recovered[0] != 3 {
		t.Fatalf("%+v", rep)
	}
	if !bytes.Contains(read(t, path), append(torn, '\n')) {
		t.Fatal("the torn line was not kept")
	}
	l.Close(ctx)

	// A second crash, this time in the middle of writing a recovery record.
	crash(t, path)
	l = open(t, Options{Path: path})
	l.Close(ctx)
	crash(t, path)
	l = open(t, Options{Path: path})
	record(t, l, 1)
	verify(t, path, l.Head())
}

func TestCrashAfterWholeLineWithoutNewline(t *testing.T) {
	path := logPath(t)
	l := open(t, Options{Path: path})
	record(t, l, 2)
	head := l.Head()
	l.Close(ctx)
	write(t, path, bytes.TrimSuffix(read(t, path), []byte("\n")))
	l = open(t, Options{Path: path})
	record(t, l, 1)
	rep := verify(t, path, head, l.Head())
	if rep.Records != 4 || len(rep.Recovered) != 1 {
		t.Fatalf("%+v", rep)
	}
}

func TestAlteredEndIsNotTakenForACrash(t *testing.T) {
	path := logPath(t)
	l := open(t, Options{Path: path})
	record(t, l, 2)
	l.Close(ctx)
	b := read(t, path)
	i := bytes.LastIndex(b, []byte("ada"))
	copy(b[i:], "eve")
	write(t, path, b)
	if _, err := Open(Options{Path: path}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open = %v, want ErrCorrupt", err)
	}
	if !bytes.Equal(read(t, path), b) {
		t.Fatal("Open changed the evidence")
	}
}

func TestFullDisk(t *testing.T) {
	for _, truncateFails := range []bool{false, true} {
		t.Run(fmt.Sprint("truncateFails=", truncateFails), func(t *testing.T) {
			path := logPath(t)
			ffs := &faultFS{}
			sink := &memSink{}
			var errs []error
			l := open(t, Options{Path: path, FS: ffs, Sinks: []Sink{sink}, OnError: func(e error) { errs = append(errs, e) }})
			record(t, l, 2)
			head := l.Head()
			ffs.set(func(f *faultFS) { f.limit, f.failTruncate = int64(len(read(t, path)))+40, truncateFails })

			if err := l.Record(ctx, Required, ev(9)); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("required on a full disk: %v", err)
			}
			if err := l.Record(ctx, BestEffort, ev(9)); err != nil {
				t.Fatalf("best effort on a full disk: %v", err)
			}
			if s := l.Stats(); s.Failed != 2 || len(errs) < 2 || l.Head() != head || len(sink.all()) != 2 {
				t.Fatalf("stats %+v errs %d head %+v sink %d", s, len(errs), l.Head(), len(sink.all()))
			}

			ffs.set(func(f *faultFS) { f.limit, f.failTruncate = 0, false })
			record(t, l, 2)
			rep := verify(t, path, head, l.Head())
			if truncateFails != (len(rep.Recovered) == 1) {
				t.Fatalf("%+v", rep)
			}
		})
	}
}

func TestFailedSync(t *testing.T) {
	path := logPath(t)
	ffs := &faultFS{}
	l := open(t, Options{Path: path, FS: ffs})
	record(t, l, 1)
	ffs.set(func(f *faultFS) { f.failSync = true })
	if err := l.Record(ctx, Required, ev(1)); !errors.Is(err, syscall.EIO) {
		t.Fatalf("%v", err)
	}
	ffs.set(func(f *faultFS) { f.failSync = false })
	record(t, l, 1)
	if rep := verify(t, path, l.Head()); rep.Records != 2 {
		t.Fatalf("%+v", rep)
	}
}

func TestFullDiskAtOpenAfterCrash(t *testing.T) {
	path := logPath(t)
	l := open(t, Options{Path: path})
	record(t, l, 2)
	l.Close(ctx)
	crash(t, path)
	ffs := &faultFS{limit: int64(len(read(t, path))) + 10}
	l = open(t, Options{Path: path, FS: ffs})
	if err := l.Record(ctx, Required, ev(0)); err == nil {
		t.Fatal("recorded on a full disk")
	}
	ffs.set(func(f *faultFS) { f.limit = 0 })
	record(t, l, 1)
	if rep := verify(t, path, l.Head()); rep.Records != 3 || len(rep.Recovered) != 1 {
		t.Fatalf("%+v", rep)
	}
}

// lineSize is the length of one test record with its newline.
func lineSize(t *testing.T) int64 {
	path := logPath(t)
	l := open(t, Options{Path: path, Now: fixed})
	record(t, l, 1)
	return int64(len(read(t, path)))
}

func fixed() time.Time { return time.Date(2027, 1, 2, 3, 4, 5, 123456789, time.UTC) }

func TestRotationBySize(t *testing.T) {
	// The second record's line also carries a real prev hash, the same length as the zero one.
	n := lineSize(t)
	for _, c := range []struct {
		max   int64
		files int // rotated files after 6 records
	}{{2 * n, 2}, {2*n - 1, 5}, {2*n + 1, 2}, {1, 5}, {-1, 0}} {
		path := logPath(t)
		l := open(t, Options{Path: path, MaxBytes: c.max, Now: fixed})
		record(t, l, 6)
		files := rotated(t, path)
		if len(files) != c.files {
			t.Errorf("max %d (line %d): %d rotated files, want %d", c.max, n, len(files), c.files)
		}
		for _, f := range files {
			if size := int64(len(read(t, f))); size > max(c.max, n) {
				t.Errorf("max %d: %s is %d bytes", c.max, f, size)
			}
		}
		if rep := verify(t, path, l.Head()); rep.Records != 6 {
			t.Errorf("%+v", rep)
		}
		// The chain continues over a restart, also when only rotated files hold records.
		l.Close(ctx)
		if c.files > 0 {
			write(t, path, nil)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			l = open(t, Options{Path: path, MaxBytes: c.max})
			record(t, l, 1)
			verify(t, path, l.Head())
		}
	}
}

func TestCrashFirstLineAfterRotation(t *testing.T) {
	path := logPath(t)
	l := open(t, Options{Path: path, MaxBytes: 1})
	record(t, l, 3)
	l.Close(ctx)
	write(t, path, read(t, path)[:25])
	l = open(t, Options{Path: path, MaxBytes: 1})
	record(t, l, 2)
	if rep := verify(t, path, l.Head()); len(rep.Recovered) != 1 || rep.Records != 5 {
		t.Fatalf("%+v", rep)
	}
}

func TestRotationByAge(t *testing.T) {
	path := logPath(t)
	now := fixed()
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	l := open(t, Options{Path: path, MaxAge: time.Hour, Now: clock})
	record(t, l, 1)
	advance(time.Hour - time.Nanosecond)
	record(t, l, 1)
	if len(rotated(t, path)) != 0 {
		t.Fatal("rotated early")
	}
	advance(time.Nanosecond)
	record(t, l, 1)
	if len(rotated(t, path)) != 1 {
		t.Fatalf("files %v", rotated(t, path))
	}
	// The age is read back from the file, not counted from the restart.
	l.Close(ctx)
	advance(time.Hour)
	l = open(t, Options{Path: path, MaxAge: time.Hour, Now: clock})
	record(t, l, 1)
	if len(rotated(t, path)) != 2 {
		t.Fatalf("files %v", rotated(t, path))
	}
	verify(t, path, l.Head())
}

func TestFailedRotationKeepsWriting(t *testing.T) {
	path := logPath(t)
	ffs := &faultFS{failRename: true}
	var failures int
	l := open(t, Options{Path: path, MaxBytes: 1, FS: ffs, OnError: func(error) { failures++ }})
	record(t, l, 3)
	if failures == 0 || len(rotated(t, path)) != 0 {
		t.Fatalf("failures %d", failures)
	}
	ffs.set(func(f *faultFS) { f.failRename = false })
	record(t, l, 2)
	if len(rotated(t, path)) == 0 || verify(t, path, l.Head()).Records != 5 {
		t.Fatal("did not rotate once it could")
	}
}

func TestRemovedFileIsNoticed(t *testing.T) {
	path := logPath(t)
	l := open(t, Options{Path: path, MaxBytes: 1})
	record(t, l, 4)
	files := rotated(t, path)
	for _, gone := range []string{files[1], files[0]} {
		saved := read(t, gone)
		if err := os.Remove(gone); err != nil {
			t.Fatal(err)
		}
		var bad *BadLine
		if _, err := VerifyFiles(path, VerifyOptions{}); !errors.As(err, &bad) || bad.File == "" {
			t.Fatalf("removing %s: %v", gone, err)
		}
		write(t, gone, saved)
	}
}

func TestRetentionByCount(t *testing.T) {
	path := logPath(t)
	ffs := &faultFS{}
	l := open(t, Options{Path: path, MaxBytes: 1, MaxFiles: 2, FS: ffs})
	record(t, l, 10)
	files := rotated(t, path)
	if len(files) > 2 {
		t.Fatalf("%d files kept", len(files))
	}
	rep := verify(t, path, l.Head())
	if rep.FirstSeq <= 1 {
		t.Fatalf("%+v", rep)
	}
	// Removing one more by hand is not covered by any retention record.
	saved := read(t, files[0])
	os.Remove(files[0])
	if _, err := VerifyFiles(path, VerifyOptions{}); err == nil {
		t.Fatal("a file removed by hand went unnoticed")
	}
	write(t, files[0], saved)
	// A file that cannot be removed is kept and tried again.
	ffs.set(func(f *faultFS) { f.failRemove = true })
	record(t, l, 4)
	verify(t, path, l.Head())
	ffs.set(func(f *faultFS) { f.failRemove = false })
	record(t, l, 2)
	if n := len(rotated(t, path)); n > 2 {
		t.Fatalf("%d files kept", n)
	}
	verify(t, path, l.Head())
}

func TestRetentionByAge(t *testing.T) {
	path := logPath(t)
	now := fixed()
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	l := open(t, Options{Path: path, MaxBytes: 1, Retain: 24 * time.Hour, Now: clock})
	record(t, l, 3)
	mu.Lock()
	now = now.Add(48 * time.Hour)
	mu.Unlock()
	record(t, l, 2)
	rep := verify(t, path, l.Head())
	if rep.FirstSeq != 4 {
		t.Fatalf("%+v files %v", rep, rotated(t, path))
	}
}

func TestAnchors(t *testing.T) {
	path := logPath(t)
	anchors := &memSink{}
	l := open(t, Options{Path: path, AnchorEvery: 5 * time.Millisecond, AnchorSinks: []Sink{anchors}})
	record(t, l, 3)
	deadline := time.Now().Add(5 * time.Second)
	for {
		m := anchors.all()
		if len(m) > 0 && m[len(m)-1].Entry.Seq == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no anchor for record 3: %d messages", len(m))
		}
		time.Sleep(time.Millisecond)
	}
	if err := l.Close(ctx); err != nil {
		t.Fatal(err)
	}
	m := anchors.all()
	last := m[len(m)-1]
	var head Head
	if err := json.Unmarshal(last.Line, &head); err != nil || !last.Anchor || head.Seq != 3 || head.Hash != last.Hash {
		t.Fatalf("%s %v", last.Line, err)
	}
	verify(t, path, head)
	b := read(t, path)
	write(t, path, b[:bytes.LastIndexByte(b[:len(b)-1], '\n')+1])
	if _, err := VerifyFiles(path, VerifyOptions{Anchors: []Head{head}}); err == nil {
		t.Fatal("a cut end went unnoticed")
	}
}

func BenchmarkRecord(b *testing.B) {
	for _, writers := range []int{1, 16, 128} {
		b.Run(fmt.Sprintf("writers=%d", writers), func(b *testing.B) {
			dir := os.Getenv("AUDIT_BENCH_DIR")
			if dir == "" {
				dir = b.TempDir()
			}
			path := filepath.Join(dir, fmt.Sprintf("bench-%d-%d.log", writers, b.N))
			l := open(b, Options{Path: path})
			defer os.Remove(path)
			var wg sync.WaitGroup
			b.ResetTimer()
			for w := range writers {
				wg.Go(func() {
					for i := w; i < b.N; i += writers {
						if err := l.Record(ctx, Required, ev(i)); err != nil {
							b.Error(err)
						}
					}
				})
			}
			wg.Wait()
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "records/s")
		})
	}
}
