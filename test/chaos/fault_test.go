//go:build chaos

package chaos

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// storageFault makes a master's saves fail for a while. It is switched on and off while the
// master runs, so that the failure starts at a moment the test knows.
type storageFault interface {
	// wrapper is the command the master is started with.
	wrapper() []string
	begin(c *cluster) error
	end(c *cluster) error
	// fired reports whether the fault really hit the master. Without this check a fault that
	// does nothing would look like a master that survives it.
	fired(c *cluster) bool
}

// --- strace ---

func needStrace(t *testing.T) {
	t.Helper()
	if out, err := exec.Command("strace", "-f", "--seccomp-bpf", "-qq", "-o", "/dev/null",
		"-e", "trace=fdatasync", "true").CombinedOutput(); err != nil {
		unavailable(t, "strace is missing or may not trace: %v %s", err, out)
	}
}

// strace builds a strace command that injects into every sync of the process it runs.
func strace(log, inject string, extra ...string) []string {
	args := []string{"strace", "-f", "--seccomp-bpf", "-qq", "-A", "-o", log, "-e", "signal=none",
		"-e", "trace=fsync,fdatasync", "-e", "inject=fsync,fdatasync:" + inject}
	// Older versions lack it. It only matters when the tests themselves are killed.
	if help, _ := exec.Command("strace", "--help").Output(); strings.Contains(string(help), "--kill-on-exit") {
		args = append(args, "--kill-on-exit")
	}
	return append(args, extra...)
}

// slowDisk makes every sync take longer. On a tmpfs or a fast SSD the time between "confirmed"
// and "saved" is too short for a kill to hit it reliably. factor multiplies -chaos.sync-delay.
func slowDisk(t *testing.T, factor int64) []string {
	needStrace(t)
	return strace("/dev/null", fmt.Sprintf("delay_exit=%d", factor*flagSync.Microseconds()))
}

// syncFault makes every sync of the database fail with EIO.
//
// strace cannot change its injections while it runs, but it looks up the path of the file at each
// call. So it is told to fail syncs of a name that does not exist yet, and renaming the open
// database to that name switches the fault on. A symlink keeps the usual name working, in case
// the master opens the file again.
type syncFault struct{ db, log string }

func newSyncFault(t *testing.T, c *cluster) *syncFault {
	needStrace(t)
	return &syncFault{db: filepath.Join(c.masterData, "tasch.db"), log: filepath.Join(c.dir, "strace.log")}
}

func (f *syncFault) failing() string   { return f.db + ".failing" }
func (f *syncFault) wrapper() []string { return strace(f.log, "error=EIO", "-P", f.failing()) }

func (f *syncFault) begin(*cluster) error {
	if err := os.Rename(f.db, f.failing()); err != nil {
		return err
	}
	return os.Symlink(f.failing(), f.db)
}

func (f *syncFault) end(*cluster) error { return os.Rename(f.failing(), f.db) }

func (f *syncFault) fired(*cluster) bool {
	out, _ := os.ReadFile(f.log)
	return strings.Contains(string(out), "INJECTED")
}

// --- file-size limit ---

// sizeLimit forbids the master to write past the present end of its database, like a quota.
type sizeLimit struct{}

func (sizeLimit) wrapper() []string { return nil }

func (sizeLimit) begin(c *cluster) error {
	info, err := os.Stat(filepath.Join(c.masterData, "tasch.db"))
	if err != nil {
		return err
	}
	return setSizeLimit(c.master.pid, uint64(info.Size()))
}

func (sizeLimit) end(c *cluster) error {
	if c.master.exited() {
		return nil // the limit went with the process
	}
	return setSizeLimit(c.master.pid, unix.RLIM_INFINITY)
}

func (sizeLimit) fired(c *cluster) bool { return c.masterLog.contains("file too large") }

func setSizeLimit(pid int, soft uint64) error {
	var limit unix.Rlimit
	if err := unix.Prlimit(pid, unix.RLIMIT_FSIZE, nil, &limit); err != nil {
		return err
	}
	limit.Cur = min(soft, limit.Max)
	return unix.Prlimit(pid, unix.RLIMIT_FSIZE, &limit, nil)
}

// --- full disk ---

// fullDisk gives the master a small file system of its own and fills it.
//
// Mounting needs a user namespace. A sleeping process holds it, so that the file system outlives
// the master; the test reaches the files through that process's root.
type fullDisk struct {
	holder *exec.Cmd
	mount  string // as the master sees it
}

const diskSize = "8m"

// newFullDisk mounts the disk over the cluster's master directory.
func newFullDisk(t *testing.T, c *cluster) *fullDisk {
	t.Helper()
	d := &fullDisk{mount: c.masterData}
	ready := filepath.Join(c.masterData, "mounted")
	d.holder = exec.Command("unshare", "--user", "--map-root-user", "--mount", "sh", "-c",
		`mount -t tmpfs -o size=`+diskSize+` tmpfs "$0" && : > "$0/mounted" && exec sleep infinity`, d.mount)
	var out strings.Builder
	d.holder.Stderr = &out
	if err := spawn(d.holder); err != nil {
		unavailable(t, "cannot start unshare: %v", err)
	}
	exited := make(chan struct{})
	go func() { _ = d.holder.Wait(); close(exited) }()
	t.Cleanup(func() { _ = d.holder.Process.Kill(); <-exited })

	inside := fmt.Sprintf("/proc/%d/root", d.holder.Process.Pid)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(inside + ready); err == nil {
			break
		}
		select {
		case <-exited:
			unavailable(t, "cannot mount a small disk in a user namespace: %s", out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("harness: the small disk was not mounted in time")
		}
	}
	c.masterData = inside + d.mount
	return d
}

func (d *fullDisk) wrapper() []string {
	return []string{"nsenter", "--user", "--mount", "--preserve-credentials",
		"--target", fmt.Sprint(d.holder.Process.Pid), "--"}
}

func (d *fullDisk) ballast(c *cluster) string { return filepath.Join(c.masterData, "ballast") }

func (d *fullDisk) begin(c *cluster) error {
	f, err := os.Create(d.ballast(c))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	block := make([]byte, 4096)
	for {
		if _, err := f.Write(block); err != nil {
			if strings.Contains(err.Error(), "no space left") {
				return nil
			}
			return err
		}
	}
}

func (d *fullDisk) end(c *cluster) error { return os.Remove(d.ballast(c)) }

func (d *fullDisk) fired(c *cluster) bool { return c.masterLog.contains("no space left") }
