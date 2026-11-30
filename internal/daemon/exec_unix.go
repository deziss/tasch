//go:build !windows

package daemon

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// processGroupGrace is how long a job's process group has to exit after SIGTERM before it is
// killed outright.
const processGroupGrace = 10 * time.Second

// prepareCommand builds the shell command for a job, in its own process group.
//
// The process group matters: exec.CommandContext's default cancellation signals only the
// direct child, which is the `sh` wrapper. `sh` does not exec-optimise a compound command, so
// anything the job backgrounded — `python train.py & wait`, nohup, setsid, make -j, torchrun's
// per-rank children — was reparented to init and kept running after a walltime kill or a
// cancel, holding the GPUs the scheduler had just marked free. Signalling the whole group
// reclaims them.
// When sb is non-nil the command is replaced by a re-execution of this binary inside new
// namespaces, which then runs the job; see sandbox.go.
func prepareCommand(ctx context.Context, cmdStr string, env []string, cg *jobCgroup, sb *sandbox) (*exec.Cmd, error) {
	interpreter, err := unixInterpreter(env)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, interpreter, "-c", cmdStr)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = env

	// Place the child into its cgroup at clone time. Writing the pid to cgroup.procs after
	// Start would leave a window in which the job runs unconfined.
	cg.apply(cmd.SysProcAttr)

	// Isolation is applied after the cgroup so both land on the same clone: the job starts
	// already confined and already inside its namespaces, with no window in between.
	if err := sb.applyTo(cmd, cmdStr); err != nil {
		return nil, err
	}

	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// A negative PID addresses the process group. SIGTERM first so a job can checkpoint,
		// then SIGKILL for anything that ignores it.
		pgid := -cmd.Process.Pid
		_ = syscall.Kill(pgid, syscall.SIGTERM)
		time.AfterFunc(processGroupGrace, func() {
			_ = syscall.Kill(pgid, syscall.SIGKILL)
		})
		return nil
	}
	// Stop waiting on inherited pipes once the grace period has passed, so a leaked descriptor
	// in a grandchild cannot keep Wait blocked forever.
	cmd.WaitDelay = processGroupGrace + 2*time.Second

	return cmd, nil
}

// runPrepared starts a command built by prepareCommand and waits for it.
//
// The worker calls this instead of cmd.Run() because on Windows a job's process is deliberately
// created suspended, so it has to be joined to its job object before anything of it runs. Keeping
// that difference behind one function is what lets the job loop stay identical on both platforms.
func runPrepared(cmd *exec.Cmd, cg *jobCgroup) error {
	return cmd.Run()
}

// unixInterpreter resolves the shell for this job and checks it exists.
//
// bash is only used when someone asked for it, because a job that pins bash and lands on a Minimal
// image without it should be told so rather than quietly run under sh and fail later on syntax the
// submitter believed was available.
func unixInterpreter(env []string) (string, error) {
	switch resolveShell(envFromList(env)) {
	case shellBash:
		path, err := exec.LookPath("bash")
		if err != nil {
			return "", fmt.Errorf("this job asked for the %q shell but bash is not installed on "+
				"this node: %w", shellBash, err)
		}
		return path, nil
	default:
		return shellSh, nil
	}
}

// envFromList turns the "K=V" slice the worker builds into a lookup map.
func envFromList(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}
