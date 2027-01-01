package ha

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/hashicorp/raft"
	boltstore "github.com/hashicorp/raft-boltdb/v2"
)

// OfflineOptions holds the settings that decide how the cluster applied its log. They must match
// the master's configuration, or a replay can end in a different state.
type OfflineOptions struct {
	MaxQueueSize int
	Weights      scheduler.FairshareWeights

	// LockTimeout is how long to wait for a master that still has the log open.
	LockTimeout time.Duration
}

// OfflineState is the replicated state of a stopped master.
//
// Nothing on disk says which entries were committed. hashicorp/raft can record that only in a
// CommitTrackingLogStore, which raft-boltdb is not, and keeps the commit index in memory otherwise.
// Entries up to SnapshotIndex were certainly committed; later ones may include a few the cluster
// never agreed on. They are applied all the same, as they would be if this master were elected.
//
// For the same reason the master to read is the one with the highest LastTerm, then the highest
// LastIndex. That is Raft's own election rule: among a majority of the masters, that one holds
// every committed entry.
type OfflineState struct {
	SnapshotIndex, SnapshotTerm uint64
	LastIndex, LastTerm         uint64

	Jobs []*scheduler.Job
	// Pruned are finished jobs the cluster had dropped from memory. They are history only.
	Pruned       []*scheduler.Job
	Groups       []*scheduler.JobGroup
	Usage        map[string]float64
	Cordons      map[string]CordonEntry
	Reservations map[string]Reservation

	// Refused is how many commands in the log the scheduler turned down, such as a submission to a
	// full queue. They changed nothing in the running cluster either.
	Refused int

	// Warnings describe what the operator should check.
	Warnings []string

	log *boltstore.BoltStore
}

// Close releases the log, and with it the lock that keeps the master from starting.
func (s *OfflineState) Close() error { return s.log.Close() }

// ReadOffline rebuilds the replicated state of a stopped master from dataDir, writing nothing.
//
// It loads the newest readable snapshot and applies the log after it. Anything that leaves the
// result in doubt is an error: a gap, an entry that cannot be read, a command it does not know. What
// the scheduler refuses is counted instead, since the running cluster refused it too.
func ReadOffline(dataDir string, opts OfflineOptions) (_ *OfflineState, err error) {
	path := filepath.Join(dataDir, "raft.db")
	if err := store.CheckBoltFile(path); err != nil {
		return nil, err
	}
	logs, err := boltstore.New(boltstore.Options{
		Path: path, BoltOptions: store.ReadOnlyOptions(opts.LockTimeout),
	})
	if err != nil {
		return nil, store.OpenError(path, err)
	}
	// Runs after RecoverDamage below, so that a panic releases the lock as well.
	defer func() {
		if err != nil {
			_ = logs.Close()
		}
	}()
	defer store.RecoverDamage(path, &err)

	r := newReplay(opts)
	st := &OfflineState{log: logs}

	snap, skipped, err := r.restoreNewest(dataDir)
	if err != nil {
		return nil, err
	}
	if snap != nil {
		st.SnapshotIndex, st.SnapshotTerm = snap.Index, snap.Term
	}
	if err := r.applyLog(logs, st); err != nil {
		if len(skipped) > 0 {
			return nil, fmt.Errorf("%w (after skipping %s)", err, skipped[0])
		}
		return nil, err
	}
	for _, s := range skipped {
		// The log normally still covers a damaged snapshot, but one received from the leader can be
		// newer than anything in it.
		if s.index > st.LastIndex {
			return nil, fmt.Errorf("%s, and the log ends at entry %d; use another master", s, st.LastIndex)
		}
		st.Warnings = append(st.Warnings, s.String()+"; the log still held everything in it")
	}

	st.Jobs, st.Pruned = r.split()
	st.Refused = r.refused
	st.Warnings = append(st.Warnings, r.warnings(st.Jobs, opts.MaxQueueSize)...)
	st.Groups = r.fsm.queue.ListGroups()
	st.Usage = r.fsm.fairshare.Snapshot()
	st.Cordons = r.fsm.cordons.Snapshot()
	st.Reservations = r.fsm.reservations.Snapshot()
	return st, nil
}

// --- Snapshots ---

var errSnapshotChecksum = errors.New("checksum does not match")

// snapshotMeta is meta.json as raft's FileSnapshotStore writes it. That store is not used here
// because opening it creates directories and a test file.
type snapshotMeta struct {
	raft.SnapshotMeta
	CRC []byte
}

// skippedSnapshot is one that could not be used.
type skippedSnapshot struct {
	name  string
	index uint64
	err   error
}

func (s skippedSnapshot) String() string {
	return fmt.Sprintf("snapshot %s (up to entry %d) is damaged: %v", s.name, s.index, s.err)
}

// restoreNewest loads the newest snapshot that is intact, as raft does at start.
func (r *replay) restoreNewest(dataDir string) (*snapshotMeta, []skippedSnapshot, error) {
	dir := filepath.Join(dataDir, "snapshots")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}

	var metas []*snapshotMeta
	var skipped []skippedSnapshot
	for _, e := range entries {
		// A .tmp directory is a snapshot that was never finished.
		if !e.IsDir() || strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		meta, err := readSnapshotMeta(filepath.Join(dir, e.Name()))
		if err != nil {
			index, nameErr := snapshotNameIndex(e.Name())
			if nameErr != nil {
				return nil, nil, nameErr
			}
			skipped = append(skipped, skippedSnapshot{e.Name(), index, err})
			continue
		}
		meta.ID = e.Name()
		metas = append(metas, meta)
	}
	sort.Slice(metas, func(i, j int) bool {
		a, b := metas[i], metas[j]
		if a.Term != b.Term {
			return a.Term > b.Term
		}
		if a.Index != b.Index {
			return a.Index > b.Index
		}
		return a.ID > b.ID
	})

	for _, meta := range metas {
		err := r.restore(filepath.Join(dir, meta.ID, "state.bin"), meta.CRC)
		if err == nil {
			return meta, skipped, nil
		}
		skipped = append(skipped, skippedSnapshot{meta.ID, meta.Index, err})
	}
	return nil, skipped, nil
}

func readSnapshotMeta(dir string) (*snapshotMeta, error) {
	data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	var meta snapshotMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("meta.json: %w", err)
	}
	if meta.Version < raft.SnapshotVersionMin || meta.Version > raft.SnapshotVersionMax {
		return nil, fmt.Errorf("unsupported snapshot version %d", meta.Version)
	}
	return &meta, nil
}

// snapshotNameIndex reads the log index from a directory name, "term-index-milliseconds".
func snapshotNameIndex(name string) (uint64, error) {
	parts := strings.Split(name, "-")
	if len(parts) == 3 {
		if index, err := strconv.ParseUint(parts[1], 10, 64); err == nil {
			return index, nil
		}
	}
	return 0, fmt.Errorf("snapshot directory %q is damaged and its name does not say what it covers", name)
}

func (r *replay) restore(path string, want []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	sum := crc64.New(crc64.MakeTable(crc64.ECMA))
	if _, err := io.Copy(sum, f); err != nil {
		return err
	}
	if !bytes.Equal(sum.Sum(nil), want) {
		return errSnapshotChecksum
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := r.fsm.Restore(io.NopCloser(bufio.NewReader(f))); err != nil {
		return err
	}
	for _, j := range r.fsm.queue.ListJobs("") {
		if scheduler.IsTerminal(j.State) {
			r.finished[j.ID] = j.EndTime
		}
	}
	return nil
}

// --- Log ---

// replay drives the real state machine and corrects what it takes from the clock.
//
// The FSM stamps start and end times, and decides what to prune, with time.Now(). During a replay
// that is the time of the export, so times are taken from the log entries instead.
type replay struct {
	fsm   *FSM
	began time.Time

	starts, ends map[string]stamp     // corrections, by job ID or attemptKey
	finished     map[string]time.Time // finished jobs in memory and when they ended
	expired      map[string]bool      // pruned by the cluster, still in the queue object
	pruned       []*scheduler.Job     // pruned by the cluster, removed from the queue object

	refused    int
	limitGuess int             // refused by a queue limit the entry does not state
	late       map[string]bool // jobs whose last command was a result that came while they were queued
}

// stamp pairs a time the FSM took from the clock with the time it stands for.
type stamp struct{ clock, actual time.Time }

func newReplay(opts OfflineOptions) *replay {
	queue := scheduler.NewGlobalScheduler()
	queue.MaxQueueSize = opts.MaxQueueSize
	usage := scheduler.NewFairshareCalculator()
	usage.Weights = opts.Weights
	return &replay{
		fsm:      NewFSM(queue, usage, NewCordons(), NewReservations()),
		began:    time.Now(),
		starts:   map[string]stamp{},
		ends:     map[string]stamp{},
		finished: map[string]time.Time{},
		expired:  map[string]bool{},
		late:     map[string]bool{},
	}
}

// applyLog applies every entry after the snapshot, which must all be there.
func (r *replay) applyLog(logs *boltstore.BoltStore, st *OfflineState) error {
	last, err := logs.LastIndex()
	if err != nil {
		return err
	}
	if last == 0 && st.SnapshotIndex == 0 {
		return errors.New("no Raft state found: the log is empty and there is no usable snapshot")
	}
	st.LastIndex, st.LastTerm = st.SnapshotIndex, st.SnapshotTerm

	for index := st.SnapshotIndex + 1; index <= last; index++ {
		var entry raft.Log
		if err := logs.GetLog(index, &entry); errors.Is(err, raft.ErrLogNotFound) {
			return fmt.Errorf("log entry %d is missing, although the log continues to %d", index, last)
		} else if err != nil {
			return fmt.Errorf("read log entry %d: %w", index, err)
		}
		// Terms never decrease in a valid log. If they do, these are leftovers of an old leader
		// that the cluster replaced.
		if entry.Index != index || entry.Term < st.LastTerm {
			return fmt.Errorf("log entry %d (index %d, term %d) does not follow term %d; use another master",
				index, entry.Index, entry.Term, st.LastTerm)
		}
		if err := r.apply(&entry); err != nil {
			return fmt.Errorf("log entry %d (term %d): %w", index, entry.Term, err)
		}
		st.LastIndex, st.LastTerm = entry.Index, entry.Term
	}
	return nil
}

func (r *replay) apply(entry *raft.Log) error {
	switch entry.Type {
	case raft.LogCommand:
	case raft.LogNoop, raft.LogBarrier, raft.LogConfiguration,
		raft.LogAddPeerDeprecated, raft.LogRemovePeerDeprecated:
		return nil // Raft's own entries; they never reach the FSM's state.
	default:
		return fmt.Errorf("unknown entry type %d", entry.Type)
	}

	cmd, err := DecodeCommand(entry.Data)
	if err != nil {
		return err
	}
	at := entry.AppendedAt
	if at.IsZero() {
		at = r.began
	}
	if cmd.Type == CmdPruneTerminal {
		r.prune(at.Add(-cmd.MaxAge()))
		return nil
	}

	ids := commandJobs(cmd)
	if slices.ContainsFunc(ids, func(id string) bool { return r.expired[id] }) {
		r.dropExpired()
	}
	for _, id := range ids {
		delete(r.late, id)
	}
	if cmd.Type == CmdComplete {
		if job, ok := r.fsm.queue.GetJob(cmd.JobID); ok && job.State == scheduler.StateQueued {
			r.late[job.ID] = true
		}
	}

	if err, failed := r.fsm.Apply(entry).(error); failed {
		var refusal scheduler.Refusal
		if !errors.As(err, &refusal) {
			return fmt.Errorf("%s: %w", cmd.Type, err)
		}
		r.refused++
		if refusal == scheduler.ErrQueueFull && cmd.QueueLimit == nil {
			r.limitGuess++
		}
	}
	for _, id := range ids {
		r.observe(id, at)
	}
	return nil
}

// warnings names the places where the cluster may have decided differently than this replay.
func (r *replay) warnings(jobs []*scheduler.Job, limit int) []string {
	var out []string
	if r.limitGuess > 0 {
		out = append(out, fmt.Sprintf("%d submission(s) from before v0.11.2 exceed max_queue_size (%d) and were "+
			"left out; if it was higher when they were made, set it back and export again", r.limitGuess, limit))
	}
	// Before v0.11.2 such a result ended the job; see scheduler.MarkCompleted.
	var ids []string
	for _, job := range jobs {
		if r.late[job.ID] && job.State == scheduler.StateQueued {
			ids = append(ids, job.ID)
		}
	}
	if len(ids) > 0 {
		sort.Strings(ids)
		out = append(out, fmt.Sprintf("%d queued job(s) had already reported a result and will run again: %s",
			len(ids), strings.Join(ids, ", ")))
	}
	return out
}

// commandJobs lists the jobs a command can change.
func commandJobs(cmd *Command) []string {
	var ids []string
	if cmd.JobID != "" {
		ids = append(ids, cmd.JobID)
	}
	if cmd.Job != nil {
		ids = append(ids, cmd.Job.ID)
	}
	for _, j := range cmd.Jobs {
		if j != nil {
			ids = append(ids, j.ID)
		}
	}
	return ids
}

// observe records what the entry written at the given time did to a job.
func (r *replay) observe(id string, at time.Time) {
	job, ok := r.fsm.queue.GetJob(id)
	if !ok {
		return
	}
	r.correct(r.starts, id, job.StartTime, at)
	r.correct(r.ends, id, job.EndTime, at)
	for _, a := range job.Attempts {
		key := attemptKey(id, a.Number)
		r.correct(r.starts, key, a.StartTime, at)
		r.correct(r.ends, key, a.EndTime, at)
	}
	r.fix(job)
	if scheduler.IsTerminal(job.State) {
		r.finished[id] = job.EndTime
	} else {
		delete(r.finished, id)
	}
}

// correct notes that value came from the clock, if it did and has changed since the last look.
func (r *replay) correct(stamps map[string]stamp, id string, value, at time.Time) {
	if value.Before(r.began) {
		delete(stamps, id) // Zero, or a time carried by the command itself.
		return
	}
	if !stamps[id].clock.Equal(value) {
		stamps[id] = stamp{clock: value, actual: at}
	}
}

// fix corrects what a replay cannot get right by itself.
func (r *replay) fix(job *scheduler.Job) {
	// Start confirmations are not in the log, so the flag would be set on every running job and say
	// that no worker had started it. The masters of a cluster ignore it for the same reason.
	job.AwaitingStart = false
	if s, ok := r.starts[job.ID]; ok {
		job.StartTime = s.actual
	}
	if s, ok := r.ends[job.ID]; ok {
		job.EndTime = s.actual
	}
	for i := range job.Attempts {
		a := &job.Attempts[i]
		key := attemptKey(job.ID, a.Number)
		if s, ok := r.starts[key]; ok {
			a.StartTime = s.actual
		}
		if s, ok := r.ends[key]; ok {
			a.EndTime = s.actual
		}
	}
}

// attemptKey is the key of an attempt's times among those of the jobs.
func attemptKey(id string, number int64) string { return fmt.Sprintf("%s/%d", id, number) }

// prune does what FSM's prune_terminal did when the entry was new.
//
// The jobs are only marked, because rebuilding the queue for each of thousands of prune entries
// would be slow. They are removed before the next command that names one of them.
func (r *replay) prune(cutoff time.Time) {
	var old []string
	for id, ended := range r.finished {
		if ended.IsZero() || !ended.After(cutoff) {
			old = append(old, id)
		}
	}
	if len(old) == 0 {
		return
	}
	// As in scheduler.PruneTerminal: without it, a job waiting for a failed one would be released.
	needed := map[string]bool{}
	for _, job := range r.fsm.queue.QueuedJobs() {
		for _, id := range job.DependsOn {
			needed[id] = true
		}
	}
	for _, id := range old {
		if !needed[id] {
			r.expired[id] = true
			delete(r.finished, id)
		}
	}
}

// split returns the jobs the cluster still knew and those it had pruned.
func (r *replay) split() (known, pruned []*scheduler.Job) {
	pruned = r.pruned
	for _, job := range r.fsm.queue.ListJobs("") {
		r.fix(job)
		if r.expired[job.ID] {
			pruned = append(pruned, job)
		} else {
			known = append(known, job)
		}
	}
	return known, pruned
}

// dropExpired removes pruned jobs from the queue, so that later commands do not find them.
func (r *replay) dropExpired() {
	known, pruned := r.split()
	r.pruned = pruned
	r.fsm.queue.Reset(known, r.fsm.queue.ListGroups())
	// The queue now holds the corrected times.
	clear(r.starts)
	clear(r.ends)
	clear(r.expired)
}
