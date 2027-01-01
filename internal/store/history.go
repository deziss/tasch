package store

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/deziss/tasch/internal/jobindex"
	"github.com/deziss/tasch/pkg/scheduler"
	bolt "go.etcd.io/bbolt"
)

// The history is a small row for each finished job, by the time it finished. A job's own record can
// hold megabytes of output, so the list of the last days is read from here instead.
//
// bucketHistoryKeys maps a job's ID to its row, because a job can finish more than once: one that
// was given up as lost may turn out to be running.
var (
	bucketHistory     = []byte("history")
	bucketHistoryKeys = []byte("history_keys")
)

// historyBatch is how many rows one transaction adds or removes. Saving a job has to wait for it.
const historyBatch = 1000

// historyKey orders rows by finish time, then by ID.
func historyKey(finished time.Time, id string) []byte {
	return append(historyTime(finished), id...)
}

func historyTime(t time.Time) []byte {
	var nanos int64
	if t.Year() >= 1970 { // outside, UnixNano is negative or undefined
		nanos = max(t.UnixNano(), 0)
	}
	return binary.BigEndian.AppendUint64(nil, uint64(nanos))
}

// putHistory brings the history in line with a job's new state.
func putHistory(tx *bolt.Tx, job *scheduler.Job) error {
	rows, keys := tx.Bucket(bucketHistory), tx.Bucket(bucketHistoryKeys)
	row := jobindex.RowOf(job)
	id, finished := []byte(job.ID), row.FinishedAt()

	var key []byte
	if !finished.IsZero() {
		key = historyKey(finished, job.ID)
	}
	if old := keys.Get(id); old != nil && !bytes.Equal(old, key) {
		if err := rows.Delete(bytes.Clone(old)); err != nil {
			return err
		}
		if key == nil {
			return keys.Delete(id)
		}
	}
	if key == nil {
		return nil
	}
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if err := rows.Put(key, data); err != nil {
		return err
	}
	return keys.Put(id, key)
}

// LoadHistory returns the rows of jobs that finished at or after the given time, oldest first.
func (s *Store) LoadHistory(since time.Time) ([]jobindex.Row, error) {
	var out []jobindex.Row
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucketHistory).Cursor()
		for k, v := c.Seek(historyTime(since)); k != nil; k, v = c.Next() {
			var r jobindex.Row
			if err := json.Unmarshal(v, &r); err != nil {
				log.Printf("[store] Skipping unreadable history row %q: %v", k, err)
				continue
			}
			out = append(out, r)
		}
		return nil
	})
	return out, err
}

// SyncHistory brings the history in line with the saved jobs, as far back as the given time. Call it
// before anything else writes.
//
// It does real work on the first start after an upgrade from v0.11.2 or earlier, when there is no
// history yet, after a longer history was configured, and after such an older version has run in
// between. It looks for what differs, so one that was cut short continues at the next start.
func (s *Store) SyncHistory(jobs []*scheduler.Job, since time.Time) error {
	known := make(map[string][]byte)
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketHistoryKeys).ForEach(func(id, key []byte) error {
			known[string(id)] = bytes.Clone(key)
			return nil
		})
	})
	if err != nil {
		return err
	}

	var differ []*scheduler.Job
	for _, j := range jobs {
		row, old := jobindex.Row{State: j.State, SubmitTime: j.SubmitTime, EndTime: j.EndTime}, known[j.ID]
		finished := row.FinishedAt()
		if finished.IsZero() && old == nil || !finished.IsZero() && finished.Before(since) {
			continue
		}
		if finished.IsZero() || !bytes.Equal(old, historyKey(finished, j.ID)) {
			differ = append(differ, j)
		}
	}
	for done := 0; done < len(differ); done += historyBatch {
		if s.beforeHistoryBatch != nil {
			if err := s.beforeHistoryBatch(); err != nil {
				return err
			}
		}
		batch := differ[done:min(done+historyBatch, len(differ))]
		if err := s.db.Update(func(tx *bolt.Tx) error {
			for _, j := range batch {
				if err := putHistory(tx, j); err != nil {
					return fmt.Errorf("history of job %q: %w", j.ID, err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// PruneHistory removes the rows of jobs that finished before the given time, and returns how many.
// The records of the jobs stay.
func (s *Store) PruneHistory(before time.Time) (int, error) {
	pruned, limit := 0, historyTime(before)
	for {
		n := 0
		err := s.db.Update(func(tx *bolt.Tx) error {
			rows, keys := tx.Bucket(bucketHistory), tx.Bucket(bucketHistoryKeys)
			var old [][]byte
			c := rows.Cursor()
			for k, _ := c.First(); k != nil && bytes.Compare(k, limit) < 0 && len(old) < historyBatch; k, _ = c.Next() {
				old = append(old, bytes.Clone(k))
			}
			for _, k := range old {
				if err := rows.Delete(k); err != nil {
					return err
				}
				if err := keys.Delete(k[len(limit):]); err != nil {
					return err
				}
			}
			n = len(old)
			return nil
		})
		if err != nil {
			return pruned, err
		}
		if pruned += n; n < historyBatch {
			return pruned, nil
		}
	}
}
