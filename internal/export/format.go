// Package export writes the state of a stopped master to one file and reads it back.
//
// The file is JSON Lines, so that it can be written and read one record at a time and inspected
// with ordinary tools. In order:
//
//	{"format":"tasch-state","version":1,"tasch_version":"…","created_at":"…","source":{…}}
//	{"kind":"job","key":"<id>","data":{…}}              any number of records
//	{"kind":"end","counts":{"job":1},"sha256":"…"}
//
// The checksum covers every byte before the last line. A file without that line is incomplete.
// Counts and checksum come last because neither is known until everything has been written.
//
// The checksum finds damage. It is not a signature: whoever can change the file can recompute it.
package export

import (
	"encoding/json"
	"errors"
	"time"
)

const (
	// FormatName identifies the file.
	FormatName = "tasch-state"

	// FormatVersion changes whenever an older reader would misread the file, which includes adding
	// a kind: an unknown one must not be skipped without anybody noticing.
	FormatVersion = 1
)

// Kind says what a record holds.
type Kind string

const (
	// KindJob is a scheduler.Job, finished or not.
	KindJob Kind = "job"
	// KindHistory is a scheduler.Job that only one master's local database or an old part of the
	// log knows. It must never be run, whatever its state says. Only in files from a cluster.
	KindHistory Kind = "history"
	// KindGroup is a scheduler.JobGroup.
	KindGroup Kind = "group"
	// KindUsage is a user's fairshare usage, a number.
	KindUsage Kind = "usage"
	// KindLocalUsage is the same from the local database of a master in a cluster. Tasch v0.11
	// charges finished jobs on the leader only, so this can be more complete than KindUsage.
	KindLocalUsage Kind = "local_usage"
	// KindDeadLetter is a scheduler.Job that used up its retries.
	KindDeadLetter Kind = "dead_letter"
	// KindCordon is a ha.CordonEntry; the key is the node.
	KindCordon Kind = "cordon"
	// KindReservation is a ha.Reservation.
	KindReservation Kind = "reservation"
	// KindUserEnv holds the workspace environment variables of one user, a map of strings.
	KindUserEnv Kind = "user_env"
	// KindSkipped is a Skipped: a record that could not be read and is not in the file.
	KindSkipped Kind = "skipped"

	kindEnd Kind = "end"
)

// Kinds lists every kind of record, in the order they are written.
var Kinds = []Kind{KindJob, KindGroup, KindUsage, KindCordon, KindReservation, KindHistory,
	KindLocalUsage, KindDeadLetter, KindUserEnv, KindSkipped}

// Source kinds.
const (
	SourceSingle = "single" // tasch.db of a single master
	SourceRaft   = "raft"   // snapshot and log of a master in a cluster
)

// Header is the first line.
type Header struct {
	Format       string    `json:"format"`
	Version      int       `json:"version"`
	TaschVersion string    `json:"tasch_version"`
	CreatedAt    time.Time `json:"created_at"`
	Source       Source    `json:"source"`
}

// Source says where the state came from. The Raft fields are zero for a single master.
type Source struct {
	Kind          string `json:"kind"`
	NodeID        string `json:"node_id,omitempty"`
	LastIndex     uint64 `json:"last_index,omitempty"`
	LastTerm      uint64 `json:"last_term,omitempty"`
	SnapshotIndex uint64 `json:"snapshot_index,omitempty"`
	SnapshotTerm  uint64 `json:"snapshot_term,omitempty"`
}

// Record is one item of state.
type Record struct {
	Kind Kind            `json:"kind"`
	Key  string          `json:"key"`
	Data json.RawMessage `json:"data"`
}

// Skipped describes a record left out because it could not be read.
type Skipped struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
	Error  string `json:"error"`
}

type footer struct {
	Kind   Kind         `json:"kind"`
	Counts map[Kind]int `json:"counts"`
	SHA256 string       `json:"sha256"`
}

// Summary describes a complete, verified file.
type Summary struct {
	Header Header
	Counts map[Kind]int
}

var (
	// ErrNotExport reports a file that is something else.
	ErrNotExport = errors.New("not a Tasch state export")
	// ErrVersion reports a format this build cannot read.
	ErrVersion = errors.New("unsupported export format version")
	// ErrIncomplete reports a file that ends early.
	ErrIncomplete = errors.New("the export is incomplete")
	// ErrUnreadable reports a record in the source that cannot be decoded.
	ErrUnreadable = errors.New("unreadable record")
	// ErrDamaged reports content that is not what was written.
	ErrDamaged = errors.New("the export is damaged")
)
