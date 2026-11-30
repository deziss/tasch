package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStateDirHonoursEnvOverride(t *testing.T) {
	want := t.TempDir()
	t.Setenv(envDataDir, want)

	got, err := StateDir()
	if err != nil {
		t.Fatalf("StateDir: %v", err)
	}
	if got != want {
		t.Errorf("StateDir = %q, want the TASCH_DATA_DIR value %q", got, want)
	}
}

func TestStateDirPrefersAnExistingSystemDir(t *testing.T) {
	sys := t.TempDir()
	t.Cleanup(swapSystemStateDir(func() string { return sys }))

	got := stateDir()
	if got != sys {
		t.Errorf("stateDir = %q, want the existing system dir %q", got, sys)
	}
	if !RuntimeDirIsShared() {
		t.Error("RuntimeDirIsShared = false while using the machine-wide directory")
	}
}

func TestStateDirFallsBackWhenSystemDirMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-created")
	t.Cleanup(swapSystemStateDir(func() string { return missing }))

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	got := stateDir()
	if got == missing {
		t.Fatal("stateDir chose a system directory that does not exist; an unprivileged run would " +
			"fail to start, and a developer in a source tree would be writing outside it")
	}
	if RuntimeDirIsShared() {
		t.Error("RuntimeDirIsShared = true while using the per-user fallback")
	}
}

func TestStateDirNeverLeavesFilesRelativeToWorkingDirWhenHomeKnown(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(envDataDir, "")
	t.Cleanup(swapSystemStateDir(func() string { return "" }))

	got := stateDir()
	want := filepath.Join(home, ".tasch")
	if got != want {
		t.Errorf("stateDir = %q, want %q", got, want)
	}
	if !filepath.IsAbs(got) {
		t.Errorf("stateDir = %q, want an absolute path so a service's working directory cannot move it", got)
	}
}

func TestStateSubdirIsInsideStateDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envDataDir, dir)

	sub, err := StateSubdir("logs")
	if err != nil {
		t.Fatalf("StateSubdir: %v", err)
	}
	if sub != filepath.Join(dir, "logs") {
		t.Errorf("StateSubdir = %q, want it inside the state directory", sub)
	}
	info, err := os.Stat(sub)
	if err != nil {
		t.Fatalf("subdir was not created: %v", err)
	}
	if !info.IsDir() {
		t.Errorf("%q is not a directory", sub)
	}
}

// swapSystemStateDir replaces the platform's system state directory for the duration of a test and
// returns the function that puts it back.
func swapSystemStateDir(fn func() string) func() {
	old := systemStateDirForTest
	systemStateDirForTest = fn
	return func() { systemStateDirForTest = old }
}
