package daemon

import (
	"runtime"
	"slices"
	"strings"
)

// Job environment.
//
// A job used to inherit the worker's whole environment. That includes TASCH_AUTH_TOKEN, which is
// enough to impersonate the worker, and anything else an operator put in the unit file. A job now
// gets the variables a process needs to start on this OS, whatever the operator lists in pass_env,
// and its own.

// reservedEnvPrefix marks variables Tasch uses itself. They never reach a job from the worker's
// environment, whatever pass_env says; a job can still set its own, such as TASCH_SHELL.
const reservedEnvPrefix = "TASCH_"

// baseEnvUnix is what a shell, an interpreter and a driver library expect to find.
var baseEnvUnix = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TZ", "LANG", "LANGUAGE", "LC_*",
	"LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH",
}

// baseEnvWindows is longer because Windows processes locate the system through variables: without
// SystemRoot, for example, Winsock fails to initialise.
var baseEnvWindows = []string{
	"PATH", "PATHEXT", "COMSPEC", "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "OS",
	"TEMP", "TMP", "HOMEDRIVE", "HOMEPATH", "USERPROFILE", "USERNAME", "USERDOMAIN", "COMPUTERNAME",
	"APPDATA", "LOCALAPPDATA", "ALLUSERSPROFILE", "PUBLIC", "PROGRAMDATA", "PROGRAMFILES*",
	"PROGRAMW6432", "COMMONPROGRAM*", "NUMBER_OF_PROCESSORS", "PROCESSOR_*", "PSMODULEPATH",
	"DRIVERDATA", "CUDA_PATH*",
}

// jobEnvironment builds a job's environment from the worker's own, the operator's pass_env list
// and the variables submitted with the job, which win.
func jobEnvironment(host, pass []string, job map[string]string) []string {
	base := baseEnvUnix
	if runtime.GOOS == "windows" {
		base = baseEnvWindows
	}

	env := make([]string, 0, len(base)+len(job))
	for _, kv := range host {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" || strings.HasPrefix(strings.ToUpper(name), reservedEnvPrefix) {
			continue
		}
		if overridden(name, job) {
			continue
		}
		if matchesEnv(name, base) || matchesEnv(name, pass) {
			env = append(env, kv)
		}
	}
	for name, value := range job {
		env = append(env, name+"="+value)
	}
	return env
}

func overridden(name string, job map[string]string) bool {
	for k := range job {
		if sameEnvName(k, name) {
			return true
		}
	}
	return false
}

// matchesEnv reports whether name is in the list. A trailing * matches any suffix.
func matchesEnv(name string, patterns []string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		if prefix, wild := strings.CutSuffix(p, "*"); wild {
			return len(name) >= len(prefix) && sameEnvName(name[:len(prefix)], prefix)
		}
		return sameEnvName(name, p)
	})
}

// sameEnvName compares two variable names the way the OS does.
func sameEnvName(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
