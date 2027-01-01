package export

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/deziss/tasch/internal/ha"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
)

// Cluster locates the Raft data of a master that is part of a cluster.
type Cluster struct {
	NodeID  string
	DataDir string

	// These must match the master's configuration; see ha.OfflineOptions.
	MaxQueueSize int
	Weights      scheduler.FairshareWeights
}

// Options controls Run.
type Options struct {
	Output       string
	StorePath    string // tasch.db
	Cluster      *Cluster
	TaschVersion string

	// Force replaces an existing Output.
	Force bool
	// SkipUnreadable leaves out records of tasch.db that cannot be decoded, and reports them.
	// Damaged Raft data always fails: each entry builds on the ones before it.
	SkipUnreadable bool
	// LockTimeout is how long to wait for a master that still has its files open.
	LockTimeout time.Duration
}

// Result describes what Run wrote.
type Result struct {
	Summary
	Skipped  []Skipped
	Warnings []string
	// Refused is how many commands in a cluster's log had no effect; see ha.OfflineState.
	Refused int
	// Workspaces is how many workspace records were left out. They describe containers on this
	// machine, so they mean nothing to another one, and later versions keep them in a local file.
	Workspaces int
}

// Run exports a stopped master. It only reads the source, whose locks it holds so that the master
// cannot start halfway.
func Run(ctx context.Context, opts Options) (*Result, error) {
	if err := checkOutput(opts); err != nil {
		return nil, err
	}
	db, err := store.OpenReadOnly(opts.StorePath, opts.LockTimeout)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	e := &exporter{ctx: ctx, opts: opts, db: db, res: &Result{}}
	header := Header{TaschVersion: opts.TaschVersion, CreatedAt: time.Now().UTC(), Source: Source{Kind: SourceSingle}}
	body := e.single
	if c := opts.Cluster; c != nil {
		state, err := ha.ReadOffline(c.DataDir, ha.OfflineOptions{
			MaxQueueSize: c.MaxQueueSize, Weights: c.Weights, LockTimeout: opts.LockTimeout,
		})
		if err != nil {
			return nil, fmt.Errorf("read the Raft data: %w", err)
		}
		defer func() { _ = state.Close() }()
		header.Source = Source{
			Kind: SourceRaft, NodeID: c.NodeID,
			LastIndex: state.LastIndex, LastTerm: state.LastTerm,
			SnapshotIndex: state.SnapshotIndex, SnapshotTerm: state.SnapshotTerm,
		}
		e.res.Warnings = append(e.res.Warnings, state.Warnings...)
		e.res.Refused = state.Refused
		body = func() error { return e.cluster(state) }
	}

	err = writeFile(opts, func(f io.Writer) error {
		w, err := newWriter(f, header)
		if err != nil {
			return err
		}
		e.w = w
		if err := body(); err != nil {
			return err
		}
		for _, s := range e.res.Skipped {
			if err := e.w.record(KindSkipped, s.Key, s); err != nil {
				return err
			}
		}
		return e.w.finish()
	}, &e.res.Summary)
	if err != nil {
		return nil, err
	}
	return e.res, nil
}

// --- Records ---

type exporter struct {
	ctx  context.Context
	opts Options
	db   *store.ReadOnly
	w    *writer
	res  *Result
}

func (e *exporter) single() error {
	if err := e.copy(store.Jobs, KindJob, checkJob); err != nil {
		return err
	}
	if err := e.copy(store.Groups, KindGroup, checkGroup); err != nil {
		return err
	}
	if err := e.localUsage(KindUsage); err != nil {
		return err
	}
	if err := e.copy(store.Cordons, KindCordon, checkAs[ha.CordonEntry]); err != nil {
		return err
	}
	if err := e.copy(store.Reservations, KindReservation, checkReservation); err != nil {
		return err
	}
	return e.localOnly()
}

// localOnly exports what a master keeps in tasch.db in either mode.
func (e *exporter) localOnly() error {
	if err := e.copy(store.DeadLetters, KindDeadLetter, checkJob); err != nil {
		return err
	}
	// Users typed these in and nothing else has a copy.
	if err := e.copy(store.UserEnv, KindUserEnv, checkAs[map[string]string]); err != nil {
		return err
	}
	return e.db.ForEach(store.Workspaces, func(string, []byte) error {
		e.res.Workspaces++
		return nil
	})
}

// cluster exports the replicated state, and from tasch.db only what Raft does not have.
func (e *exporter) cluster(state *ha.OfflineState) error {
	known := make(map[string]bool, len(state.Jobs)+len(state.Pruned))
	writeJobs := func(kind Kind, jobs []*scheduler.Job) error {
		for _, job := range jobs {
			if known[job.ID] {
				continue
			}
			known[job.ID] = true
			if err := e.write(kind, job.ID, job); err != nil {
				return err
			}
		}
		return nil
	}

	if err := writeJobs(KindJob, state.Jobs); err != nil {
		return err
	}
	groups := make(map[string]bool, len(state.Groups))
	for _, g := range state.Groups {
		groups[g.GroupID] = true
		if err := e.write(KindGroup, g.GroupID, g); err != nil {
			return err
		}
	}
	if err := writeMap(e, KindUsage, state.Usage); err != nil {
		return err
	}
	if err := writeMap(e, KindCordon, state.Cordons); err != nil {
		return err
	}
	if err := writeMap(e, KindReservation, state.Reservations); err != nil {
		return err
	}

	if err := writeJobs(KindHistory, state.Pruned); err != nil {
		return err
	}
	unfinished := 0
	err := e.db.ForEach(store.Jobs, func(key string, value []byte) error {
		if known[key] {
			return nil // Raft's copy is the one that counts, even if this one is unreadable.
		}
		job, err := decodeJob(key, value)
		if err != nil {
			return e.unreadable(store.Jobs, key, err)
		}
		if !scheduler.IsTerminal(job.State) {
			unfinished++
		}
		return e.write(KindHistory, key, json.RawMessage(value))
	})
	if err != nil {
		return err
	}
	if unfinished > 0 {
		e.warn("%d unfinished job(s) are in tasch.db but unknown to the cluster; they were exported as "+
			"history and will not run", unfinished)
	}
	if err := e.localUsage(KindLocalUsage); err != nil {
		return err
	}

	// A follower's copies of these are normally out of date, so they are not evidence of anything
	// lost, but leaving them out has to be visible.
	if err := e.warnLocal(store.Groups, "group(s)", func(k string) bool { return groups[k] }); err != nil {
		return err
	}
	if err := e.warnLocal(store.Cordons, "cordon(s)", func(k string) bool {
		_, ok := state.Cordons[k]
		return ok
	}); err != nil {
		return err
	}
	if err := e.warnLocal(store.Reservations, "reservation(s)", func(k string) bool {
		_, ok := state.Reservations[k]
		return ok
	}); err != nil {
		return err
	}
	return e.localOnly()
}

func (e *exporter) warnLocal(bucket store.Bucket, what string, replicated func(string) bool) error {
	n := 0
	err := e.db.ForEach(bucket, func(key string, _ []byte) error {
		if !replicated(key) {
			n++
		}
		return nil
	})
	if n > 0 {
		e.warn("%d %s in tasch.db are unknown to the cluster and were left out", n, what)
	}
	return err
}

func (e *exporter) warn(format string, args ...any) {
	e.res.Warnings = append(e.res.Warnings, fmt.Sprintf(format, args...))
}

func (e *exporter) write(kind Kind, key string, v any) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	return e.w.record(kind, key, v)
}

func writeMap[V any](e *exporter, kind Kind, m map[string]V) error {
	for _, key := range slices.Sorted(maps.Keys(m)) {
		if err := e.write(kind, key, m[key]); err != nil {
			return err
		}
	}
	return nil
}

// copy exports a bucket as it is stored. Decoding serves only to check each record: writing the
// decoded value would lose any field this build does not know.
func (e *exporter) copy(bucket store.Bucket, kind Kind, check func(key string, value []byte) error) error {
	return e.db.ForEach(bucket, func(key string, value []byte) error {
		if err := check(key, value); err != nil {
			return e.unreadable(bucket, key, err)
		}
		return e.write(kind, key, json.RawMessage(value))
	})
}

func (e *exporter) localUsage(kind Kind) error {
	return e.db.ForEach(store.Usage, func(key string, value []byte) error {
		var usage map[string]float64
		if err := decode(value, &usage); err != nil {
			return e.unreadable(store.Usage, key, err)
		}
		return writeMap(e, kind, usage)
	})
}

func (e *exporter) unreadable(bucket store.Bucket, key string, err error) error {
	if !e.opts.SkipUnreadable {
		return fmt.Errorf("%w: %q in %s: %v", ErrUnreadable, key, bucket, err)
	}
	e.res.Skipped = append(e.res.Skipped, Skipped{Bucket: string(bucket), Key: key, Error: err.Error()})
	return nil
}

func decode(value []byte, v any) error {
	if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return errors.New("the record is null")
	}
	return json.Unmarshal(value, v)
}

func checkAs[T any](_ string, value []byte) error {
	var v T
	return decode(value, &v)
}

func checkID(key, id string) error {
	if id != key {
		return fmt.Errorf("the record has the ID %q", id)
	}
	return nil
}

func decodeJob(key string, value []byte) (*scheduler.Job, error) {
	var job scheduler.Job
	if err := decode(value, &job); err != nil {
		return nil, err
	}
	return &job, checkID(key, job.ID)
}

func checkJob(key string, value []byte) error {
	_, err := decodeJob(key, value)
	return err
}

func checkGroup(key string, value []byte) error {
	var g scheduler.JobGroup
	if err := decode(value, &g); err != nil {
		return err
	}
	return checkID(key, g.GroupID)
}

func checkReservation(key string, value []byte) error {
	var r ha.Reservation
	if err := decode(value, &r); err != nil {
		return err
	}
	return checkID(key, r.ID)
}

// --- Output file ---

// checkOutput refuses a path that would destroy something, above all the source itself.
func checkOutput(opts Options) error {
	sources := []string{opts.StorePath}
	if opts.Cluster != nil {
		sources = append(sources, filepath.Join(opts.Cluster.DataDir, "raft.db"))
		if inside(opts.Output, opts.Cluster.DataDir) {
			return fmt.Errorf("%s is inside the Raft data directory; choose another place", opts.Output)
		}
	}
	info, err := os.Lstat(opts.Output)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, source := range sources {
		if s, err := os.Stat(source); err == nil && os.SameFile(s, info) {
			return fmt.Errorf("%s is the master's own data; choose another file", opts.Output)
		}
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", opts.Output)
	}
	if !opts.Force {
		return fmt.Errorf("%s: %w (use --force to replace it)", opts.Output, fs.ErrExist)
	}
	return nil
}

// inside reports whether path lies in dir, whatever names or links lead there.
func inside(path, dir string) bool {
	want, err := os.Stat(dir)
	if err != nil {
		return false
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return false
	}
	// Without resolving links first, the parents of a linked directory would be the wrong ones.
	parent := filepath.Dir(path)
	if real, err := filepath.EvalSymlinks(parent); err == nil {
		parent = real
	}
	for {
		if info, err := os.Stat(parent); err == nil && os.SameFile(info, want) {
			return true
		}
		next := filepath.Dir(parent)
		if next == parent {
			return false
		}
		parent = next
	}
}

// writeFile puts the finished file in place in one step, so that Output is never half an export.
// The file is read back before that, and sum is filled from what was read.
func writeFile(opts Options, write func(io.Writer) error, sum *Summary) (err error) {
	dir := filepath.Dir(opts.Output)
	f, err := os.CreateTemp(dir, ".tasch-export-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()

	if err := write(f); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	read, err := Read(f, nil)
	if err != nil {
		return fmt.Errorf("check the written file: %w", err)
	}
	*sum = *read
	if err := f.Close(); err != nil {
		return err
	}
	// Somebody may have created the file in the meantime.
	if err := checkOutput(opts); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), opts.Output); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir makes the rename itself durable. Windows cannot sync a directory.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
