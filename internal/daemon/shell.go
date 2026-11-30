package daemon

import "strings"

// Shell selection for jobs, shared by every platform.
//
// A job's command string was written by a person who had some machine in mind, and in a mixed
// cluster the worker that runs it may be running a different OS than the submitter's laptop. Tasch
// therefore defaults to the interpreter guaranteed to exist on each OS, but lets a single job pin
// the one it needs via the TASCH_SHELL environment variable. Without that, a PowerShell script
// submitted from Windows either fails with sh parse errors on a Linux worker or has to be rewritten
// for every target.
//
// A variable in the job's own environment is used rather than a new protocol field so the pin
// applies to exactly one job, travels with the job through the queue, and needs no schema change.
const (
	// shellAuto means "whatever this OS defaults to".
	shellAuto = "auto"
	// shellCmd is cmd.exe, guaranteed present on every Windows SKU including Server Core.
	shellCmd = "cmd"
	// shellPowerShell covers both powershell.exe (5.1, in-box) and pwsh (7+, side-by-side).
	shellPowerShell = "powershell"
	// shellSh and shellBash are the Unix interpreters. sh is the POSIX floor every supported
	// distro has; bash is opt-in for jobs that use its syntax.
	shellSh   = "sh"
	shellBash = "bash"

	// shellEnvVar is how a submitter pins the interpreter for one job.
	shellEnvVar = "TASCH_SHELL"
)

// workerShell is the node-wide default from tasch.yaml, normalised at worker startup.
var workerShell string

// setWorkerShell records the node-wide shell default. An unrecognised value is stored as "no
// opinion" so a typo falls back to the platform default instead of failing every job on the node.
func setWorkerShell(shell string) { workerShell = normaliseShell(shell) }

// normaliseShell maps the spellings a person is likely to type onto a canonical value, returning
// "" for anything unrecognised or empty.
func normaliseShell(shell string) string {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "":
		return ""
	case shellAuto:
		return shellAuto
	case shellCmd, "command_prompt", "commandprompt", "batch", "bat", "cmd.exe":
		return shellCmd
	case shellPowerShell, "pwsh", "ps", "powershell.exe":
		return shellPowerShell
	case shellSh, "posix", "/bin/sh":
		return shellSh
	case shellBash, "/bin/bash":
		return shellBash
	default:
		return ""
	}
}

// resolveShell decides which interpreter runs a job: the job's own pin wins, then the worker's
// configured default, then "auto".
//
// The job's pin has to win. In a mixed cluster a submitter knows what their script is written for
// and the worker cannot infer it - `dir` means something different on each OS, and no amount of
// inspection of the command string is reliable enough to guess.
func resolveShell(env map[string]string) string {
	if pin := normaliseShell(env[shellEnvVar]); pin != "" {
		return pin
	}
	if workerShell != "" && workerShell != shellAuto {
		return workerShell
	}
	return shellAuto
}
