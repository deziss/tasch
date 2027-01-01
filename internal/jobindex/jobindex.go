// Package jobindex answers lists, searches and counts of jobs without touching the scheduler.
//
// Listing used to copy every job under the scheduler's lock. With a hundred thousand of them, a few
// open consoles held up dispatching. The index has its own copy of what a list shows, kept up to
// date by the scheduler's change hook, and readers work on a snapshot of it.
package jobindex

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/deziss/tasch/pkg/scheduler"
	"github.com/google/btree"
)

// maxText is how much of a command or requirement a row keeps. Lists show one line of it, and a
// script of a megabyte must not be held in memory for a week.
const maxText = 1024

// Row is what a list shows about a job. It is also what the history keeps on disk, so fields may be
// added but not renamed.
type Row struct {
	ID          string    `json:"id"`
	State       string    `json:"state"`
	Command     string    `json:"cmd,omitempty"`
	Requirement string    `json:"req,omitempty"`
	WorkerNode  string    `json:"node,omitempty"`
	User        string    `json:"user,omitempty"`
	Account     string    `json:"acct,omitempty"`
	Partition   string    `json:"part,omitempty"`
	GroupID     string    `json:"group,omitempty"`
	ArrayID     string    `json:"array,omitempty"`
	ArrayIndex  int       `json:"idx,omitempty"`
	Priority    int       `json:"prio,omitempty"`
	GPUs        int       `json:"gpus,omitempty"`
	CPUs        int       `json:"cpus,omitempty"`
	MemoryMB    int       `json:"mem,omitempty"`
	RetryCount  int       `json:"retries,omitempty"`
	SubmitTime  time.Time `json:"submit"`
	StartTime   time.Time `json:"start,omitzero"`
	EndTime     time.Time `json:"end,omitzero"`
}

// RowOf returns the row for a job.
func RowOf(j *scheduler.Job) Row {
	return Row{
		ID: j.ID, State: j.State, Command: shorten(j.Command), Requirement: shorten(j.Requirement),
		WorkerNode: j.WorkerNode, User: j.User, Account: j.Account, Partition: j.Partition,
		GroupID: j.GroupID, ArrayID: j.ArrayID, ArrayIndex: j.ArrayIndex, Priority: j.Priority,
		GPUs: j.GPUsRequired, CPUs: j.CPUsRequired, MemoryMB: j.MemoryRequiredMB, RetryCount: j.RetryCount,
		SubmitTime: j.SubmitTime, StartTime: j.StartTime, EndTime: j.EndTime,
	}
}

// FinishedAt is when a finished job ended, and zero for any other job. A damaged record without an
// end time counts from its submission, so that it does not stay for ever.
func (r *Row) FinishedAt() time.Time {
	if !scheduler.IsTerminal(r.State) {
		return time.Time{}
	}
	if r.EndTime.IsZero() {
		return r.SubmitTime
	}
	return r.EndTime
}

// shorten cuts a text to maxText bytes, at the end of a character. It copies, because a slice would
// keep the whole text in memory.
func shorten(s string) string {
	if len(s) <= maxText {
		return s
	}
	end := maxText
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return strings.Clone(s[:end])
}

// entry is a row in the index. Snapshots share entries, so a change replaces the entry; only the
// priority is changed in place, because fair share recalculates it for the whole queue at once.
type entry struct {
	row      Row
	priority atomic.Int64
	submit   int64  // Unix nanoseconds
	finished int64  // Unix seconds, 0 if it has not
	text     string // everything that is searched, in lower case
	group    *group // nil for a job that belongs to no array or distributed job
}

// group is an array or a distributed job.
type group struct {
	id     string
	newest atomic.Int64 // latest submit time of any of its tasks, also of those pruned since
	tasks  int
}

// Index holds a row for every job that is waiting, running or recently finished.
type Index struct {
	mu     sync.Mutex
	rows   *btree.BTreeG[*entry]
	byID   map[string]*entry
	groups map[string]*group
}

// New returns an empty index.
func New() *Index {
	return &Index{
		rows: btree.NewG(32, before), byID: make(map[string]*entry), groups: make(map[string]*group),
	}
}

// before is the order of the index: newest first, and by ID within the same instant.
func before(a, b *entry) bool {
	if a.submit != b.submit {
		return a.submit > b.submit
	}
	return a.row.ID < b.row.ID
}

// Put records a job's new state. It is quick, and never calls back into the scheduler.
func (x *Index) Put(j *scheduler.Job) { x.PutRow(RowOf(j)) }

// PutRow is Put for a row read from the history.
func (x *Index) PutRow(r Row) {
	e := newEntry(r)
	x.mu.Lock()
	defer x.mu.Unlock()
	x.putLocked(e)
}

func newEntry(r Row) *entry {
	e := &entry{row: r, submit: unixNano(r.SubmitTime)}
	if end := r.FinishedAt(); !end.IsZero() {
		e.finished = end.Unix()
	}
	e.priority.Store(int64(r.Priority))
	e.text = strings.ToLower(strings.Join(
		[]string{r.ID, r.Command, r.User, r.WorkerNode, r.Partition, r.Account}, "\x00"))
	return e
}

func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0 // UnixNano is undefined for it
	}
	return t.UnixNano()
}

func (x *Index) putLocked(e *entry) {
	old := x.byID[e.row.ID]
	if id := groupID(&e.row); id != "" {
		g := x.groups[id]
		if g == nil {
			g = &group{id: id}
			x.groups[id] = g
		}
		g.tasks++
		e.group = g
		g.newest.Store(max(g.newest.Load(), e.submit))
	}
	if old != nil {
		x.removeLocked(old)
	}
	x.byID[e.row.ID] = e
	x.rows.ReplaceOrInsert(e)
}

func (x *Index) removeLocked(e *entry) {
	delete(x.byID, e.row.ID)
	x.rows.Delete(e)
	if g := e.group; g != nil {
		if g.tasks--; g.tasks == 0 {
			delete(x.groups, g.id)
		}
	}
}

func groupID(r *Row) string {
	if r.ArrayID != "" {
		return r.ArrayID
	}
	return r.GroupID
}

// SetPriority records a priority that fair share has recalculated.
func (x *Index) SetPriority(id string, priority int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if e := x.byID[id]; e != nil {
		e.priority.Store(int64(priority))
	}
}

// Reset replaces the unfinished jobs, when a master loads a snapshot from another one. Finished jobs
// stay: a snapshot holds only the most recent of them.
func (x *Index) Reset(jobs []*scheduler.Job) {
	known := make(map[string]bool, len(jobs))
	for _, j := range jobs {
		known[j.ID] = true
		x.Put(j)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for id, e := range x.byID {
		if e.finished == 0 && !known[id] {
			x.removeLocked(e)
		}
	}
}

// Prune forgets jobs that finished before the given time, and returns how many.
func (x *Index) Prune(before time.Time) int {
	var old []*entry
	x.snapshot().Ascend(func(e *entry) bool {
		if e.finished != 0 && e.finished < before.Unix() {
			old = append(old, e)
		}
		return true
	})
	pruned := 0
	for _, e := range old {
		x.mu.Lock()
		if x.byID[e.row.ID] == e { // it may have changed since the snapshot
			x.removeLocked(e)
			pruned++
		}
		x.mu.Unlock()
	}
	return pruned
}

// snapshot returns the rows as they are now. Taking one costs next to nothing.
func (x *Index) snapshot() *btree.BTreeG[*entry] {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.rows.Clone()
}
