// State directory resolution.
//
// Tasch keeps its database, PID file, job scratch and logs in one directory. Which directory that
// is depends on the OS, and getting it wrong on Windows is not a cosmetic problem: a service runs
// as LocalSystem, whose profile is C:\Windows\System32\config\systemprofile, so a home-directory
// default puts the replicated log inside the OS's registry hive directory. That breaks on reboot
// ordering, is invisible to operators and backup, and is exactly where an administrator least
// expects a growing database to be.
//
// The rule is the same on every platform: use the system-wide directory when it exists, otherwise
// fall back to the user's own. On Linux the system directory is created by the packaging, which is
// why the existence check is load-bearing — a developer running from a source tree must not start
// writing to /var/lib. TASCH_DATA_DIR overrides both.
package config

import (
	"os"
	"path/filepath"
	"strings"
)

// envDataDir pins the state directory explicitly. It is how a service, a container or a test
// declares where Tasch may write, independent of which account happens to be running it.
const envDataDir = "TASCH_DATA_DIR"

// StateDir returns the directory Tasch keeps its state in, creating it if needed.
//
// The returned path is guaranteed to exist unless it could not be created, in which case the error
// says which path failed — a daemon that cannot write its own database must report that rather than
// start and fail later with something unrelated.
func StateDir() (string, error) {
	dir := stateDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return dir, &os.PathError{Op: "create state directory", Path: dir, Err: err}
	}
	return dir, nil
}

// stateDir resolves the path without touching the filesystem, so callers that only want to report
// a location (config validate, service status) do not create directories as a side effect.
func stateDir() string {
	if v := strings.TrimSpace(os.Getenv(envDataDir)); v != "" {
		return v
	}
	if sys := systemStateDir(); sys != "" {
		// Only prefer it when it already exists, so an unprivileged run in a source tree keeps its
		// files in the tree rather than failing on a directory it may not create.
		if info, err := os.Stat(sys); err == nil && info.IsDir() {
			return sys
		}
	}
	return userStateDir()
}

// userStateDir is the per-user fallback: ~/.tasch on Unix, %USERPROFILE%\.tasch on Windows.
func userStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		// Nowhere better to go: the working directory is what the old code did, and it keeps a
		// non-standard deployment working instead of refusing to start.
		return "."
	}
	return filepath.Join(home, ".tasch")
}

// systemStateDirForTest lets a test substitute the platform's machine-wide directory. It is nil in
// production; the indirection exists because the real answer differs per OS and the interesting
// behaviour is the fallback, which is the same everywhere.
var systemStateDirForTest func() string

func systemStateDir() string {
	if systemStateDirForTest != nil {
		return systemStateDirForTest()
	}
	return platformStateDir()
}

// SystemStateDir returns the machine-wide state directory for this OS, or "" when the platform has
// no such convention.
func SystemStateDir() string { return systemStateDir() }

// StateSubdir returns dir's child inside the state directory, creating it. Used for logs and job
// scratch so both live beside the database and one path is enough to back the node up.
func StateSubdir(name string) (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	sub := filepath.Join(dir, name)
	if err := os.MkdirAll(sub, 0o750); err != nil {
		return sub, err
	}
	return sub, nil
}

// RuntimeDirIsShared reports whether the state directory is the machine-wide one, which matters when
// warning a user that a second node on the same host would collide with the first.
func RuntimeDirIsShared() bool {
	sys := systemStateDir()
	return sys != "" && stateDir() == sys
}
