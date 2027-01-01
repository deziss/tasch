package store

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

// Bucket names one kind of record in the database.
type Bucket string

const (
	Jobs         Bucket = "jobs"
	Groups       Bucket = "groups"
	Usage        Bucket = "fairshare"
	DeadLetters  Bucket = "dead_letters"
	Cordons      Bucket = "cordons"
	Reservations Bucket = "reservations"
	Workspaces   Bucket = "workspaces"
	UserEnv      Bucket = "workspace_user_env"
)

// ErrInUse reports a database that another process, normally a running master, holds open.
var ErrInUse = errors.New("the database is in use; is the master still running?")

// ReadOnly reads a stopped master's database without changing it.
//
// Open is no use for that: it creates buckets, stamps the schema version and migrates. While a
// ReadOnly is open its shared file lock also keeps a master from starting.
type ReadOnly struct {
	db *bolt.DB
}

// OpenReadOnly opens the database at path, waiting at most lockTimeout for another process.
func OpenReadOnly(path string, lockTimeout time.Duration) (_ *ReadOnly, err error) {
	defer RecoverDamage(path, &err)

	if err := CheckBoltFile(path); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, ReadOnlyOptions(lockTimeout))
	if err != nil {
		return nil, OpenError(path, err)
	}
	if err := db.View(checkSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &ReadOnly{db: db}, nil
}

// ReadOnlyOptions are the bbolt options for reading a file a master may have open.
func ReadOnlyOptions(lockTimeout time.Duration) *bolt.Options {
	return &bolt.Options{ReadOnly: true, Timeout: lockTimeout}
}

// CheckBoltFile refuses an empty file, which bbolt would otherwise try to initialise.
func CheckBoltFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return fmt.Errorf("%s is empty", path)
	}
	return nil
}

// OpenError turns bbolt's bare "timeout" into ErrInUse.
func OpenError(path string, err error) error {
	if errors.Is(err, bolterrors.ErrTimeout) {
		return fmt.Errorf("%s: %w", path, ErrInUse)
	}
	return fmt.Errorf("open %s: %w", path, err)
}

// RecoverDamage turns a panic into an error: bbolt panics when it meets a damaged page.
func RecoverDamage(path string, err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("%s is damaged: %v", path, r)
	}
}

func checkSchema(tx *bolt.Tx) error {
	meta := tx.Bucket(bucketMeta)
	if meta == nil {
		return nil // Written before versioning existed, which Open also reads as version 1.
	}
	raw := meta.Get(keySchemaVersion)
	if raw == nil {
		return nil
	}
	found, err := strconv.Atoi(string(raw))
	if err != nil {
		return fmt.Errorf("database schema version %q is not a number", raw)
	}
	if found > SchemaVersion {
		return fmt.Errorf("%w: database is version %d, this build supports %d",
			ErrSchemaTooNew, found, SchemaVersion)
	}
	if found < SchemaVersion {
		return fmt.Errorf("database is version %d, this build reads %d; start and stop the master "+
			"once to upgrade it", found, SchemaVersion)
	}
	return nil
}

// ForEach passes every record in a bucket to fn, undecoded, so that the caller decides what an
// unreadable one means. value is only valid during the call.
func (r *ReadOnly) ForEach(bucket Bucket, fn func(key string, value []byte) error) (err error) {
	defer RecoverDamage(r.db.Path(), &err)
	return r.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucket))
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error { return fn(string(k), v) })
	})
}

// Close releases the database and its lock.
func (r *ReadOnly) Close() error { return r.db.Close() }
