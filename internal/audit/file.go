package audit

// The files of a log: the current one at Options.Path, and rotated ones beside it named after the
// sequence number of their first record, so that names sort in chain order without trusting clocks.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const seqDigits = 20

func rotatedName(path string, firstSeq uint64) string {
	return fmt.Sprintf("%s.%0*d", path, seqDigits, firstSeq)
}

// rotatedFiles returns the rotated files of path, oldest first.
func rotatedFiles(fsys FS, path string) ([]string, error) {
	entries, err := fsys.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		suffix, ok := strings.CutPrefix(e.Name(), filepath.Base(path)+".")
		if _, err := strconv.ParseUint(suffix, 10, 64); ok && err == nil && len(suffix) == seqDigits {
			names = append(names, filepath.Join(filepath.Dir(path), e.Name()))
		}
	}
	slices.Sort(names)
	return names, nil
}

// VerifyFiles checks the log at path together with its rotated files. On a log that is being
// written it can fail if a rotation happens meanwhile, or on a half-written last line: run it
// again.
func VerifyFiles(path string, opts VerifyOptions) (Report, error) {
	var fsys osFS
	names, err := rotatedFiles(fsys, path)
	if err != nil {
		return Report{}, err
	}
	if _, err := os.Stat(path); err == nil {
		names = append(names, path)
	} else if !errors.Is(err, fs.ErrNotExist) || len(names) == 0 {
		return Report{}, err
	}
	v := newVerifier(opts)
	for _, name := range names {
		f, err := os.Open(name)
		if err != nil {
			return v.rep, err
		}
		err = v.read(name, f)
		_ = f.Close()
		if err != nil {
			return v.rep, err
		}
	}
	return v.rep, v.finish(names[0])
}

// writer holds the state of the current file.
type writer struct {
	o    *Options
	f    File // nil until opened, and after any failure
	size int64

	head      Head
	firstSeq  uint64    // of the first record in the current file; 0 if it has none
	firstTime time.Time // and its time

	needNewline bool      // the file ends in the middle of a line
	recovery    *Recovery // to be written before anything else
	rescan      bool      // the file may not be what the fields above say
}

func (w *writer) open() error {
	f, err := w.o.FS.OpenFile(w.o.Path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	// A file from elsewhere may be readable by others.
	err = f.Chmod(0o600)
	if err == nil {
		err = w.o.FS.SyncDir(filepath.Dir(w.o.Path))
	}
	if err != nil {
		_ = f.Close()
		return err
	}
	w.f = f
	return nil
}

// scan opens the current file and reads where the chain stands.
func (w *writer) scan() error {
	if w.f == nil {
		if err := w.open(); err != nil {
			return fmt.Errorf("audit log: %w", err)
		}
	}
	info, err := w.f.Stat()
	if err != nil {
		return fmt.Errorf("audit log: %w", err)
	}
	var (
		head      Head
		firstSeq  uint64
		firstTime time.Time
		torn      []TornLine
		altered   error // a complete line that does not match, after the last good one
		ended     = true
	)
	br := bufio.NewReader(io.NewSectionReader(w.f, 0, info.Size()))
	for {
		l, err := readLine(br)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("audit log: reading %s: %w", w.o.Path, err)
		}
		ended = l.ended
		if !complete(l.data) {
			torn = append(torn, l.torn)
			continue
		}
		e, hash, err := decode(l.data)
		if err != nil {
			altered = err
			continue
		}
		head, torn, altered = Head{Seq: e.Seq, Hash: hash, Time: e.Time}, nil, nil
		if firstSeq == 0 {
			firstSeq, firstTime = e.Seq, e.Time
		}
	}
	if altered != nil || len(torn) > maxTorn {
		return fmt.Errorf("%w: %s: %v", ErrCorrupt, w.o.Path, altered)
	}
	if head.Seq == 0 {
		// A new file, or a crash before its first record: the chain is in the rotated files.
		if head, err = w.lastRotated(); err != nil {
			return err
		}
	}

	w.size, w.head, w.firstSeq, w.firstTime = info.Size(), head, firstSeq, firstTime
	w.needNewline, w.recovery, w.rescan = !ended, nil, false
	if !ended || len(torn) > 0 {
		w.recovery = &Recovery{Torn: torn}
	}
	return nil
}

func (w *writer) lastRotated() (Head, error) {
	names, err := rotatedFiles(w.o.FS, w.o.Path)
	if err != nil {
		return Head{}, fmt.Errorf("audit log: %w", err)
	}
	if len(names) == 0 {
		return Head{Hash: zeroHash}, nil
	}
	return w.lastRecord(names[len(names)-1])
}

// lastRecord reads the final record of a rotated file without reading all of it.
func (w *writer) lastRecord(name string) (Head, error) {
	f, err := w.o.FS.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return Head{}, fmt.Errorf("audit log: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Head{}, fmt.Errorf("audit log: %w", err)
	}
	from := max(info.Size()-maxLine-1, 0)
	br := bufio.NewReader(io.NewSectionReader(f, from, info.Size()-from))
	var last []byte
	for {
		l, err := readLine(br)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Head{}, fmt.Errorf("audit log: reading %s: %w", name, err)
		}
		last = l.data
	}
	if complete(last) {
		if e, hash, err := decode(last); err == nil {
			return Head{Seq: e.Seq, Hash: hash, Time: e.Time}, nil
		}
	}
	return Head{}, fmt.Errorf("%w: %s does not end in a record", ErrCorrupt, name)
}

// ensure makes the current file ready to write.
func (w *writer) ensure() error {
	if w.rescan {
		return w.scan()
	}
	if w.f == nil {
		return w.open()
	}
	return nil
}

// due reports whether a record should start a new file instead of making this one newSize long.
func (w *writer) due(newSize int64, now time.Time) bool {
	return w.o.MaxBytes > 0 && newSize > w.o.MaxBytes ||
		w.o.MaxAge > 0 && !w.firstTime.IsZero() && now.Sub(w.firstTime) >= w.o.MaxAge
}

// pendingWrite is a group of records that will be written and synced together.
type pendingWrite struct {
	buf   []byte
	head  Head
	first Head // of the first record in buf
	msgs  []Message
}

func (p *pendingWrite) add(e Entry, now time.Time) ([]byte, Message, error) {
	e.Version, e.Seq, e.Time, e.Prev = formatVersion, p.head.Seq+1, now, p.head.Hash
	line, hash, err := encode(&e)
	if err != nil {
		return nil, Message{}, err
	}
	return line, Message{Entry: e, Hash: hash, Line: line}, nil
}

func (p *pendingWrite) take(line []byte, m Message) {
	p.buf = append(append(p.buf, line...), '\n')
	p.head = Head{Seq: m.Entry.Seq, Hash: m.Hash, Time: m.Entry.Time}
	if p.first.Seq == 0 {
		p.first = p.head
	}
	p.msgs = append(p.msgs, m)
}

// commit writes as many of the batch as fit in the current file and says how many it dealt with,
// successfully or not. rotate means a new file is needed before the next one fits.
func (w *writer) commit(batch []request, mayRotate bool) (n int, msgs []Message, rotate bool, err error) {
	if err := w.ensure(); err != nil {
		return len(batch), nil, false, err
	}
	p := pendingWrite{head: w.head}
	now := w.o.Now().UTC()
	if w.recovery != nil {
		// It has to sit in the same file as the lines it names.
		mayRotate = false
		line, m, err := p.add(Entry{Event: Event{Action: "audit.recovered"}, Recovery: w.recovery}, now)
		if err != nil {
			return len(batch), nil, false, err
		}
		p.take(line, m)
	}
	for ; n < len(batch); n++ {
		line, m, err := p.add(Entry{Event: batch[n].event}, now)
		if err != nil {
			return len(batch), nil, false, err
		}
		size := w.size + int64(len(p.buf))
		if mayRotate && size > 0 && w.due(size+int64(len(line))+1, now) {
			break
		}
		p.take(line, m)
	}
	if len(p.buf) == 0 {
		return 0, nil, true, nil
	}
	if err := w.flush(p); err != nil {
		return n, nil, false, err
	}
	return n, p.msgs, false, nil
}

// commitPending writes the recovery record, if one is waiting.
func (w *writer) commitPending() ([]Message, error) {
	if w.recovery == nil {
		return nil, nil
	}
	_, msgs, _, err := w.commit(nil, false)
	return msgs, err
}

// commitMeta writes a record of the log's own, ignoring the size limit.
func (w *writer) commitMeta(e Entry) ([]Message, error) {
	msgs, err := w.commitPending()
	if err != nil {
		return nil, err
	}
	if err := w.ensure(); err != nil {
		return nil, err
	}
	p := pendingWrite{head: w.head}
	e.Action = "audit.pruned"
	line, m, err := p.add(e, w.o.Now().UTC())
	if err != nil {
		return nil, err
	}
	p.take(line, m)
	if err := w.flush(p); err != nil {
		return nil, err
	}
	return append(msgs, p.msgs...), nil
}

// flush writes and syncs. On failure the file is cut back to what it was, so that a record is in
// the log exactly when its caller was told so; if even that fails, the next write finds whatever
// is there and records it like a crash.
func (w *writer) flush(p pendingWrite) error {
	buf := p.buf
	if w.needNewline {
		buf = append([]byte{'\n'}, buf...)
	}
	_, err := w.f.WriteAt(buf, w.size)
	if err == nil {
		err = w.f.Sync()
	}
	if err != nil {
		if terr := w.f.Truncate(w.size); terr != nil {
			w.rescan = true
		}
		// After a failed sync the file's state in memory cannot be trusted; open it afresh.
		_ = w.f.Close()
		w.f = nil
		return fmt.Errorf("audit log: writing %s: %w", w.o.Path, err)
	}
	w.size += int64(len(buf))
	w.head = p.head
	w.needNewline, w.recovery = false, nil
	if w.firstSeq == 0 {
		w.firstSeq, w.firstTime = p.first.Seq, p.first.Time
	}
	return nil
}

// rotate moves the current file aside. The next write creates the new one.
func (w *writer) rotate() error {
	if w.firstSeq == 0 {
		return errors.New("audit log: nothing to rotate")
	}
	name := rotatedName(w.o.Path, w.firstSeq)
	names, err := rotatedFiles(w.o.FS, w.o.Path)
	if err != nil {
		return fmt.Errorf("audit log rotation: %w", err)
	}
	if slices.Contains(names, name) {
		return fmt.Errorf("audit log rotation: %s already exists", name)
	}
	// Closed first: Windows does not rename an open file.
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	if err := w.o.FS.Rename(w.o.Path, name); err != nil {
		return fmt.Errorf("audit log rotation: %w", err)
	}
	w.size, w.firstSeq, w.firstTime = 0, 0, time.Time{}
	return nil
}

// expired returns the oldest rotated file if retention says it should go, with its last record.
func (w *writer) expired() (string, *Pruned, error) {
	if w.o.MaxFiles <= 0 && w.o.Retain <= 0 {
		return "", nil, nil
	}
	names, err := rotatedFiles(w.o.FS, w.o.Path)
	if err != nil || len(names) == 0 {
		return "", nil, err
	}
	tooMany := w.o.MaxFiles > 0 && len(names) > w.o.MaxFiles
	if !tooMany && w.o.Retain <= 0 {
		return "", nil, nil
	}
	last, err := w.lastRecord(names[0])
	if err != nil {
		return "", nil, err
	}
	if !tooMany && w.o.Now().Sub(last.Time) <= w.o.Retain {
		return "", nil, nil
	}
	return names[0], &Pruned{ThroughSeq: last.Seq, ThroughHash: last.Hash}, nil
}
