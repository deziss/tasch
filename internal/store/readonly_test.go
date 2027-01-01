package store

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
	bolt "go.etcd.io/bbolt"
)

const testLockWait = 100 * time.Millisecond

func TestReadOnlyReadsRecordsAndLeavesTheFileAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasch.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveJob(&scheduler.Job{ID: "j1", User: "alice"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	ro, err := OpenReadOnly(path, testLockWait)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	if err := ro.ForEach(Jobs, func(key string, _ []byte) error {
		keys = append(keys, key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}

	if len(keys) != 1 || keys[0] != "j1" {
		t.Errorf("keys = %v, want [j1]", keys)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("reading changed the database file")
	}
}

func TestReadOnlyRefusesADatabaseInUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasch.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	if _, err := OpenReadOnly(path, testLockWait); !errors.Is(err, ErrInUse) {
		t.Fatalf("err = %v, want ErrInUse", err)
	}
}

// A path mistake must not leave an empty database behind for the master to start from.
func TestReadOnlyDoesNotCreateAMissingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasch.db")
	if _, err := OpenReadOnly(path, testLockWait); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the file was created: %v", err)
	}
}

func TestReadOnlyRefusesANewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasch.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketMeta).Put(keySchemaVersion, []byte(strconv.Itoa(SchemaVersion+1)))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(path, testLockWait); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("err = %v, want ErrSchemaTooNew", err)
	}
}

// A database from before reservations or workspaces existed has no such buckets, and nothing may
// add them here.
func TestReadOnlyAcceptsMissingBuckets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasch.db")
	db, err := bolt.Open(path, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(path, testLockWait)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	if err := ro.ForEach(Reservations, func(string, []byte) error {
		t.Error("a missing bucket produced a record")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
