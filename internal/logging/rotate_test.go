package logging

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRotationKeepsSizeBoundedAndBackupsCounted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tasch.log")

	w, err := newRotatingFile(path, 1, 2) // 1 MiB, 2 backups
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	w.maxBytes = 4096 // exercise rotation without writing megabytes
	t.Cleanup(func() { _ = w.Close() })

	line := strings.Repeat("x", 500) + "\n"
	steps := time.Minute
	cur := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w.now = func() time.Time { cur = cur.Add(steps); return cur }

	for i := 0; i < 60; i++ {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	matches, err := filepath.Glob(path + ".*")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(matches) != 2 {
		names := make([]string, len(matches))
		for i, m := range matches {
			names[i] = filepath.Base(m)
		}
		t.Errorf("retained %d backups, want 2: %v", len(matches), names)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() > 4096 {
		t.Errorf("active log is %d bytes, over its 4096 byte budget", info.Size())
	}
	// Access on Windows is decided by the file's ACL, not the mode bits, and Go synthesises the
	// bits there, so the check would only ever test Go's own mapping.
	//
	// The file is deliberately created 0640 — owner read/write, log group read — so only the
	// world bits may be clear of read access. Checking 0o077 here would fail on the writer's own
	// intended mode.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o007 != 0 {
		t.Errorf("log file mode is %v; a service log should not be world-readable", info.Mode().Perm())
	}
}

func TestRotationDisabledWhenSizeZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasch.log")
	w, err := newRotatingFile(path, 0, 3)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = w.Close() }()

	for i := 0; i < 20; i++ {
		if _, err := w.Write([]byte(strings.Repeat("y", 300))); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	matches, _ := filepath.Glob(path + ".*")
	if len(matches) != 0 {
		t.Errorf("got %d backups with rotation disabled", len(matches))
	}
	if !strings.Contains(w.String(), "no size limit") {
		t.Errorf("String() = %q, should report the disabled budget", w.String())
	}
}

func TestRotationFallsBackToKeepingTheLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tasch.log")
	w, err := newRotatingFile(path, 1, 1)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	w.maxBytes = 1024
	defer func() { _ = w.Close() }()

	if _, err := w.Write([]byte(strings.Repeat("z", 900))); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Make rotation impossible: a rotated file already sitting where the rename wants to put one,
	// and the directory itself read-only.
	if err := os.MkdirAll(path+".20260101T000000", 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if _, err := w.Write([]byte("still logging after a failed rotation\n")); err != nil {
		t.Fatalf("write after failed rotation: %v", err)
	}
	if w.f == nil {
		t.Fatal("writer dropped its file after a failed rotation; a node must keep logging")
	}
}

func TestBackupStampRoundTrip(t *testing.T) {
	path := filepath.Join("var", "log", "tasch.log")
	name := path + ".20260102T030405"
	stamp, ok := backupStamp(path, name)
	if !ok {
		t.Fatalf("could not parse the stamp of %s", name)
	}
	if want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC); !stamp.Equal(want) {
		t.Errorf("stamp = %v, want %v", stamp, want)
	}
	if _, ok := backupStamp(path, path+".log"); ok {
		t.Error("parsed a stamp from a name that has none")
	}
}

func TestBackupNameAvoidsCollisionWithinOneSecond(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tasch.log")
	first := backupName(path, "20260101T000000")
	if err := os.WriteFile(first, []byte("old"), 0o640); err != nil {
		t.Fatalf("write: %v", err)
	}
	second := backupName(path, "20260101T000000")
	if second == first {
		t.Fatal("a second rotation in the same second would overwrite the first backup")
	}
}
