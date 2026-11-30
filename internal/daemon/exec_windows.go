//go:build windows

package daemon

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// processGroupGrace is how long a job's process tree has to exit before it is killed outright.
const processGroupGrace = 10 * time.Second

// powershellEncoded renders a command as the base64 UTF-16LE blob -EncodedCommand expects.
//
// Quoting a command into a PowerShell argument list by hand is not reliably possible: |, &, ", '
// and ` all mean something at that position, and the rules differ between powershell.exe and
// pwsh. -EncodedCommand hands the shell a single opaque token and the exact string the submitter
// wrote, which is the only way a job containing metacharacters reaches the shell intact.
func powershellEncoded(command string) string {
	encoded := base64.StdEncoding.EncodeToString(utf16Bytes(command))
	return "-NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand " + encoded
}

// utf16Bytes converts a string to the little-endian UTF-16 byte sequence PowerShell decodes.
func utf16Bytes(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, len(units)*2)
	for _, u := range units {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

// buildCommand creates the job's process suspended, ready to be confined by startConfined.
//
// "auto" on Windows means cmd.exe: the interpreter guaranteed to exist on every SKU including
// Server Core, where PowerShell may be absent or locked down by execution policy. Tasch still lets
// one job pin PowerShell, because a job written for it has no other way to say so.
func buildCommand(ctx context.Context, command string, env []string) (*exec.Cmd, error) {
	shells := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			shells[k] = v
		}
	}

	var cmd *exec.Cmd
	switch resolveShell(shells) {
	case shellPowerShell:
		path, err := exec.LookPath("powershell.exe")
		if err != nil {
			return nil, fmt.Errorf("this job asked for the %q shell but powershell.exe is not on "+
				"this node's PATH: %w", shellPowerShell, err)
		}
		cmd = exec.CommandContext(ctx, path, strings.Fields(powershellEncoded(command))...)
	default:
		cmd = exec.CommandContext(ctx, "cmd.exe", "/d", "/s", "/c", command)
	}

	// cmd.Env replaces the environment rather than extending it, so the node's own variables have to
	// be carried over explicitly. Jobs are expected to see them - that is what the worker does on
	// every platform, and it is the only reason things like SystemRoot, ComSpec and a machine-wide
	// CUDA_PATH reach a job at all - with the job's own values last so they win. os/exec removes the
	// resulting duplicates case-insensitively, keeping the later entry.
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
		// CREATE_SUSPENDED is what makes confinement race-free; startConfined resumes the process
		// only after it has joined its job object. CREATE_NEW_PROCESS_GROUP keeps console control
		// events addressed to the daemon's own console from reaching the job.
		CreationFlags: windows.CREATE_SUSPENDED | syscall.CREATE_NEW_PROCESS_GROUP,
	}
	return cmd, nil
}

// startConfined starts a job already inside its job object.
//
// The ordering here is the whole point and cannot be rearranged: the process is created suspended,
// joined to the job, and only then allowed to run. Starting it and assigning it afterwards would
// usually appear to work, which is what makes it a nasty bug - there is a window in which the job
// executes outside its memory and process ceilings, and a job that allocates or forks immediately
// spends that window doing exactly the thing the ceiling exists to prevent.
func startConfined(cmd *exec.Cmd, cg *jobCgroup) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	if cg == nil {
		// Limits could not be created for this job, so it runs unconfined and only needs to be
		// resumed. The worker has already logged that limits are unavailable.
		return resumeProcessThreads(cmd.Process.Pid)
	}

	if err := cg.attach(cmd.Process.Pid); err != nil {
		// The process is still suspended, so nothing of the job has run and killing it here leaves
		// no trace. Resuming it instead would run the job unconstrained while the scheduler
		// believes it is confined.
		_ = cmd.Process.Kill()
		return err
	}
	return resumeProcessThreads(cmd.Process.Pid)
}

// runCommand starts a prepared command confined to its job object and waits for it.
//
// This replaces cmd.Run(): a command prepared on Windows is created suspended precisely so it can
// be joined to its job object first, so Run would start it and then wait forever on a process that
// nobody resumed.
func runCommand(cmd *exec.Cmd, cg *jobCgroup) error {
	if err := startConfined(cmd, cg); err != nil {
		return err
	}
	return cmd.Wait()
}

// prepareCommand builds the shell command for a job and wires cancellation to its job object.
//
// The job object is what makes cancellation complete. exec's default cancellation signals only the
// direct child, which on Windows is the cmd.exe wrapper, and Windows has no process group to
// signal instead. The previous implementation shelled out to `taskkill /F /T`, which walks the
// parent-child chain and therefore misses any descendant whose intermediate parent had already
// exited - the ordinary shape of a backgrounded trainer whose launcher returned. Those survivors
// kept holding GPUs the scheduler had already handed to the next job. TerminateJobObject kills the
// kernel's membership set instead, so depth and parentage do not matter.
//
// sb is unused: Windows has no equivalent of the namespace isolation Linux provides, and a worker
// configured for it refuses jobs rather than running them unconfined. See sandbox_other.go.
func prepareCommand(ctx context.Context, cmdStr string, env []string, cg *jobCgroup, sb *sandbox) (*exec.Cmd, error) {
	if sb != nil {
		return nil, fmt.Errorf("job isolation was requested but is not available on Windows")
	}

	cmd, err := buildCommand(ctx, cmdStr, env)
	if err != nil {
		return nil, err
	}

	cmd.Cancel = func() error {
		// Terminate the whole job first. If there is no job object, or the kernel refused, fall
		// back to the direct child so a cancel never silently does nothing.
		if cg.terminate() {
			return nil
		}
		if cmd.Process == nil {
			return nil
		}
		if err := cmd.Process.Kill(); err == nil {
			return nil
		}
		kill := exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid))
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := kill.Run(); err != nil {
			return fmt.Errorf("could not stop the job: %w", err)
		}
		return nil
	}
	// Stop waiting on inherited pipes once the grace period has passed, so a leaked descriptor in a
	// surviving grandchild cannot keep Wait blocked forever.
	cmd.WaitDelay = processGroupGrace + 2*time.Second

	return cmd, nil
}

// runPrepared starts a command built by prepareCommand and waits for it. runCommand is the
// confined path; this name is the one the worker calls, so the job loop reads identically on every
// platform.
func runPrepared(cmd *exec.Cmd, cg *jobCgroup) error {
	return runCommand(cmd, cg)
}

// limitsCaveat explains, once at startup, what a job object cannot do. Windows confines jobs, but
// not identically to cgroups, and an operator comparing behaviour across a mixed cluster needs to
// know which differences are real.
func limitsCaveat() string {
	return "job objects enforce memory and process ceilings and kill a job whole tree, but there is " +
		"no OOM killer: a job exceeding its memory reservation fails inside the job and exits with " +
		"its own error, not an out-of-memory message"
}
