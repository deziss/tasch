package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestKnownNodesSurviveAReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// A database from v0.11.2 has never held any.
	if got, err := s.LoadNodes(); err != nil || len(got) != 0 {
		t.Fatalf("before the first save: %v, %v", got, err)
	}

	seen := time.Unix(1_800_000_000, 0).UTC()
	if err := s.SaveNodes(map[string]KnownNode{"a": {Details: "old", LastSeen: seen}, "b": {LastSeen: seen}}); err != nil {
		t.Fatal(err)
	}
	// What is saved replaces what was there, so that a forgotten node does not come back.
	want := map[string]KnownNode{"a": {Details: `{"gpu_count":2}`, LastSeen: seen.Add(time.Minute)}}
	if err := s.SaveNodes(want); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if got, err := s.LoadNodes(); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("after a reopen: %v, %v; want %v", got, err, want)
	}

	// One unreadable record must not cost the others.
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketNodes).Put([]byte("broken"), []byte("{"))
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadNodes(); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("with an unreadable record: %v, %v; want %v", got, err, want)
	}
}
