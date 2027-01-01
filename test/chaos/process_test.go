//go:build chaos

package chaos

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// process is one running tasch. pid is tasch's own, also when a wrapper such as strace started it.
type process struct {
	cmd  *exec.Cmd
	pid  int
	done chan struct{} // closed once the process is gone and its output is read
}

// spawn starts cmd so that it dies with the test process, which covers a crash or a timeout of the
// tests themselves. Linux ties that to the thread that started the child, hence a thread that
// lives for ever.
func spawn(cmd *exec.Cmd) error {
	errc := make(chan error)
	spawnQueue <- func() {
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		errc <- cmd.Start()
	}
	return <-errc
}

var spawnQueue = func() chan func() {
	q := make(chan func())
	go func() {
		runtime.LockOSThread()
		for start := range q {
			start()
		}
	}()
	return q
}()

// startTasch runs `tasch start`, optionally behind a wrapper command. Its environment holds only
// what is given here, so nothing of the developer's own Tasch setup leaks in.
func startTasch(wrapper []string, config, dataDir string, log io.Writer) (*process, error) {
	args := append(append([]string{}, wrapper...), taschBin, "start", "--config="+config)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dataDir, "TASCH_DATA_DIR=" + dataDir}
	// Through a pipe: a file-size limit on the process must hit its database, not its log.
	cmd.Stdout, cmd.Stderr = log, log
	cmd.WaitDelay = 2 * time.Second
	if err := spawn(cmd); err != nil {
		return nil, err
	}
	p := &process{cmd: cmd, pid: cmd.Process.Pid, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()

	// A wrapper either becomes tasch (nsenter) or has it as a child (strace).
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		if exe(cmd.Process.Pid) == taschBin {
			return p, nil
		}
		for _, child := range children(cmd.Process.Pid) {
			if exe(child) == taschBin {
				p.pid = child
				return p, nil
			}
		}
		if p.exited() {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	<-p.done
	return nil, fmt.Errorf("%s did not start tasch", args[0])
}

func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *process) signal(sig syscall.Signal) {
	if !p.exited() {
		_ = syscall.Kill(p.pid, sig)
	}
}

// stop asks the process to end and kills it if it does not.
func (p *process) stop(grace time.Duration) {
	p.signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(grace):
		p.kill()
	}
}

// kill ends the process the way a crash does and waits until it is gone.
func (p *process) kill() {
	p.signal(syscall.SIGKILL)
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		_ = p.cmd.Process.Kill() // the wrapper
		<-p.done
	}
}

func exe(pid int) string {
	path, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	return path
}

func children(pid int) []int {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var pids []int
	for _, field := range strings.Fields(string(raw)) {
		if n, err := strconv.Atoi(field); err == nil {
			pids = append(pids, n)
		}
	}
	return pids
}

// listeningPorts returns the TCP ports a process listens on.
func listeningPorts(pid int) []int {
	sockets := map[string]bool{}
	fds, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", pid))
	for _, fd := range fds {
		if target, _ := os.Readlink(fd); strings.HasPrefix(target, "socket:[") {
			sockets[strings.Trim(target, "socket:[]")] = true
		}
	}
	var ports []int
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		raw, _ := os.ReadFile(table)
		for _, line := range strings.Split(string(raw), "\n") {
			// sl local_address rem_address st tx:rx tr:when retrnsmt uid timeout inode
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != "0A" || !sockets[f[9]] {
				continue
			}
			_, hex, _ := strings.Cut(f[1], ":")
			if port, err := strconv.ParseInt(hex, 16, 32); err == nil {
				ports = append(ports, int(port))
			}
		}
	}
	return ports
}
