package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// rotatingFile is a size-bounded log writer that keeps a fixed number of older files.
//
// Rotation exists because a service runs unattended for months. An unbounded text log on the system
// volume eventually fills it, and a full system volume takes down far more than Tasch, so "we did
// not think about the log" is not an acceptable answer for a daemon installed on a server. The
// default budget is a couple of hundred megabytes.
//
// Rotation happens on write rather than on a timer: a log that never grows needs no files, and a log
// that grows fast is bounded at the moment it would otherwise become a problem.
type rotatingFile struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int

	f      *os.File
	size   int64
	now    func() time.Time
	closed bool
}

// newRotatingFile opens path for appending, creating its directory if needed.
//
// maxSizeMB <= 0 disables rotation and appends forever, which is the right behaviour for someone who
// deliberately configured log_max_size_mb: 0 and lets an external tool (logrotate, journald) own the
// file's lifetime.
func newRotatingFile(path string, maxSizeMB, maxBackups int) (*rotatingFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("creating log directory %s: %w", filepath.Dir(path), err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return nil, fmt.Errorf("opening log file %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("sizing log file %s: %w", path, err)
	}
	if maxBackups < 0 {
		maxBackups = 0
	}
	return &rotatingFile{
		path:       path,
		maxBytes:   int64(maxSizeMB) * 1024 * 1024,
		maxBackups: maxBackups,
		f:          f,
		size:       info.Size(),
		now:        time.Now,
	}, nil
}

// Write implements io.Writer. slog and the standard log package both write whole records, so a
// rotation between records cannot split a line.
func (r *rotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, fmt.Errorf("log file %s is closed", r.path)
	}
	if r.maxBytes > 0 && r.size+int64(len(p)) > r.maxBytes {
		if err := r.rotateLocked(); err != nil {
			// Keep writing to the original file rather than losing the log entirely; a log that
			// outgrows its budget is recoverable, a node with no diagnostics is not.
			fmt.Fprintf(os.Stderr, "tasch: log rotation failed: %v\n", err)
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// rotateLocked closes the current file, shifts the numbered backups and reopens a fresh file.
func (r *rotatingFile) rotateLocked() error {
	if err := r.f.Close(); err != nil {
		r.f = nil
		return err
	}
	r.f = nil

	stamp := r.now().UTC().Format("20060102T150405")
	backup := backupName(r.path, stamp)
	if err := os.Rename(r.path, backup); err != nil {
		return fmt.Errorf("renaming %s to %s: %w", r.path, backup, err)
	}

	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("reopening log file %s: %w", r.path, err)
	}
	r.f = f
	r.size = 0

	r.pruneLocked()
	return nil
}

// pruneLocked deletes the oldest backups beyond the configured count.
func (r *rotatingFile) pruneLocked() {
	if r.maxBackups == 0 {
		return
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(r.path), filepath.Base(r.path)+".*"))
	if err != nil {
		return
	}
	sort.Strings(matches)
	// Timestamped names sort oldest-first, so everything before the newest maxBackups is deleted.
	if excess := len(matches) - r.maxBackups; excess > 0 {
		for _, old := range matches[:excess] {
			_ = os.Remove(old)
		}
	}
}

// Close releases the file. Writes after Close fail rather than reopening, so a leaked logger cannot
// resurrect a file the process was shutting down.
func (r *rotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.f == nil {
		return nil
	}
	return r.f.Close()
}

// backupName builds the rotated name, e.g. tasch.log.20250101T000000. A second rotation inside the
// same second gets a numeric suffix so it cannot overwrite the first.
func backupName(path, stamp string) string {
	name := path + "." + stamp
	if _, err := os.Stat(name); err == nil {
		for i := 1; i < 1000; i++ {
			candidate := fmt.Sprintf("%s.%d", name, i)
			if _, err := os.Stat(candidate); err != nil {
				return candidate
			}
		}
	}
	return name
}

// backupStamp parses the timestamp out of a rotated name. Used by tests and by anything that wants to
// report how old the oldest retained log is.
func backupStamp(path, name string) (time.Time, bool) {
	base := filepath.Base(name)
	prefix := filepath.Base(path) + "."
	if !strings.HasPrefix(base, prefix) {
		return time.Time{}, false
	}
	stamp := strings.TrimPrefix(base, prefix)
	if i := strings.IndexByte(stamp, '.'); i > 0 {
		stamp = stamp[:i]
	}
	if len(stamp) != 15 {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102T150405", stamp)
	return t, err == nil
}

// String reports the destination and budget, for the startup line that tells an operator where to
// look when the node misbehaves.
func (r *rotatingFile) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.maxBytes <= 0 {
		return r.path + " (no size limit)"
	}
	return r.path + " (" + strconv.FormatInt(r.maxBytes/(1024*1024), 10) + " MiB, " +
		strconv.Itoa(r.maxBackups) + " backups)"
}
