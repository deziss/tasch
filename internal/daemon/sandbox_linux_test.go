//go:build linux

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/deziss/tasch/internal/config"
)

// The sandbox works by re-executing the tasch binary, which a test binary is not. These tests
// point the re-exec at a helper inside the test binary instead, so the real namespace setup —
// clone flags, mounts, pivot_root, the init supervisor — is exercised rather than mocked.
const sandboxHelperEnv = "TASCH_TEST_SANDBOX_HELPER"

// TestSandboxInitHelper is the re-exec target. It is not a test: `go test` runs it, finds the
// marker environment variable, and hands control to the real sandbox entry point.
func TestSandboxInitHelper(t *testing.T) {
	if os.Getenv(sandboxHelperEnv) != "1" {
		t.Skip("helper process, not a test")
	}
	// SandboxInit does not return: it becomes the job's supervisor and exits with its status.
	SandboxInit()
}

// useTestHelper redirects the sandbox re-exec into this test binary for the duration of a test.
func useTestHelper(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	prev := sandboxReexec
	sandboxReexec = func() (string, []string, error) {
		return self, []string{"sandbox-helper", "-test.run=TestSandboxInitHelper"}, nil
	}
	t.Cleanup(func() { sandboxReexec = prev })
}

// sandboxProbeEnv marks the mount probe helper. It is separate from the sandbox helper marker so
// the two helpers cannot be confused for each other.
const sandboxProbeEnv = "TASCH_TEST_SANDBOX_MOUNT_PROBE"

// TestSandboxMountProbe is the second helper. It runs inside the namespaces requireNamespaces
// clones and performs the first thing buildSandbox does: detach mount propagation. That step,
// not namespace creation, is what a locked-down host refuses — GitHub's ubuntu runners create
// user namespaces happily and then fail the remount, which the sandbox reports as exit 126.
// Probing the real syscall is the only way a test can tell "unsupported" from "broken".
func TestSandboxMountProbe(t *testing.T) {
	if os.Getenv(sandboxProbeEnv) != "1" {
		t.Skip("probe process, not a test")
	}
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		fmt.Fprintf(os.Stderr, "make mounts private: %v\n", err)
		os.Exit(1)
	}
}

// requireNamespaces skips when this host will not run a sandbox. Two things have to hold: the
// kernel must allow the namespaces the worker clones, and a process inside them must be allowed
// to make its mounts private. Some CI runners and hardened hosts pass the first and refuse the
// second, so both are probed — otherwise every sandbox test fails for an environmental reason
// instead of skipping.
func requireNamespaces(t *testing.T) {
	t.Helper()
	if err := sandboxSupportErr(); err != nil {
		skipSandbox(t, "namespaces unavailable here: %v", err)
	}
	probe := exec.Command("/bin/true")
	probe.SysProcAttr = sandboxProbeProcAttr()
	if err := probe.Run(); err != nil {
		skipSandbox(t, "cannot create namespaces here: %v", err)
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	// No argument may come before the flag: parsing stops at the first one that is not a flag, so
	// the child would ignore -test.run, run this whole suite, fail, and make every test here skip.
	mountProbe := exec.Command(self, "-test.run=^TestSandboxMountProbe$")
	mountProbe.SysProcAttr = sandboxProbeProcAttr()
	mountProbe.Env = append(os.Environ(), sandboxProbeEnv+"=1")
	var stderr bytes.Buffer
	mountProbe.Stderr = &stderr
	if err := mountProbe.Run(); err != nil {
		skipSandbox(t, "cannot build a sandbox here (namespaces exist but mounts are refused): %v (%s)",
			err, strings.TrimSpace(stderr.String()))
	}
}

// sandboxProbeProcAttr is the clone set the worker uses, with the single-uid mapping a
// non-root test process needs.
func sandboxProbeProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC |
			syscall.CLONE_NEWUTS | syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}},
	}
}

// asExitError unwraps the error from a finished command into an *exec.ExitError.
func asExitError(err error, target **exec.ExitError) bool {
	return errors.As(err, target)
}

// runSandboxed executes a command under the given sandbox config and returns its combined
// output and the error from Run.
func runSandboxed(t *testing.T, cfg *config.Config, command string, env map[string]string) (string, error) {
	t.Helper()
	useTestHelper(t)

	sb, err := newSandbox(cfg, "test-"+strings.ToLower(t.Name()), env)
	if err != nil {
		t.Fatalf("newSandbox: %v", err)
	}
	t.Cleanup(func() { _ = sb.Close() })

	jobEnv := append(os.Environ(), sandboxHelperEnv+"=1")
	for k, v := range env {
		jobEnv = append(jobEnv, k+"="+v)
	}

	cmd, err := prepareCommand(context.Background(), command, jobEnv, nil, sb)
	if err != nil {
		t.Fatalf("prepareCommand: %v", err)
	}

	// stdout and stderr are captured separately, and only stdout is asserted on. The helper
	// writes diagnostics to stderr, and under `go test -cover` the Go runtime adds its own —
	// the instrumented binary cannot reach its coverage directory once it has pivoted into the
	// sandbox. Reading combined output made those messages part of what the assertions parsed,
	// so the tests failed for a reason that had nothing to do with isolation.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if stderr.Len() > 0 {
		t.Logf("sandbox stderr: %s", stderr.String())
	}
	return stdout.String(), runErr
}

func sandboxCfg(t *testing.T, mode string) *config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Sandbox.Mode = mode
	cfg.Sandbox.ScratchDir = filepath.Join(t.TempDir(), "scratch")
	cfg.Sandbox.TmpfsSizeMB = 16
	return cfg
}

// A job in private mode must not be able to read the paths the worker keeps its state and
// credentials in — that is the point of masking them.
func TestPrivateSandboxMasksState(t *testing.T) {
	requireNamespaces(t)

	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, "token")
	if err := os.WriteFile(secret, []byte("super-secret-token"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg := sandboxCfg(t, config.SandboxPrivate)
	cfg.Sandbox.MaskedPaths = []string{secretDir}

	out, err := runSandboxed(t, cfg, "cat "+secret+" 2>&1; echo exit=$?", nil)
	if err != nil {
		t.Fatalf("job failed to run: %v (output %q)", err, out)
	}
	if strings.Contains(out, "super-secret-token") {
		t.Fatalf("masked file was readable inside the sandbox: %q", out)
	}
	if !strings.Contains(out, "exit=1") {
		t.Fatalf("expected the read to fail, got %q", out)
	}
}

// The job's /tmp must be its own. Two jobs sharing /tmp can read each other's intermediate
// files, and a job can plant a file another will pick up.
func TestPrivateSandboxHasPrivateTmp(t *testing.T) {
	requireNamespaces(t)

	marker := "/tmp/tasch-sandbox-marker"
	t.Cleanup(func() { _ = os.Remove(marker) })

	cfg := sandboxCfg(t, config.SandboxPrivate)
	out, err := runSandboxed(t, cfg, "echo written > "+marker+" && ls /tmp | wc -l", nil)
	if err != nil {
		t.Fatalf("job failed: %v (output %q)", err, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a file the job wrote to /tmp appeared on the host's /tmp")
	}
}

// A PID namespace is what stops one job signalling another's processes. The clearest evidence
// is that the job's own shell is PID 1's child in a namespace holding almost nothing.
func TestPrivateSandboxHasOwnProcessTable(t *testing.T) {
	requireNamespaces(t)

	cfg := sandboxCfg(t, config.SandboxPrivate)
	out, err := runSandboxed(t, cfg, "ls /proc | grep -c '^[0-9]*$'", nil)
	if err != nil {
		t.Fatalf("job failed: %v (output %q)", err, out)
	}
	// init, the job's shell, and the ls/grep pipeline. A host process table has hundreds.
	if got := strings.TrimSpace(out); got == "" || len(got) > 2 {
		t.Fatalf("expected a nearly empty process table, saw %q entries", got)
	}
}

// Strict mode's promise is that nothing outside the configured binds exists. A file in the
// worker's own temp directory is exactly the kind of thing that must be gone.
func TestStrictSandboxHidesHostFilesystem(t *testing.T) {
	requireNamespaces(t)

	hostDir := t.TempDir()
	hostFile := filepath.Join(hostDir, "data.txt")
	if err := os.WriteFile(hostFile, []byte("host data"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg := sandboxCfg(t, config.SandboxStrict)
	out, err := runSandboxed(t, cfg, "cat "+hostFile+" 2>&1; echo exit=$?", nil)
	if err != nil {
		t.Fatalf("job failed to run: %v (output %q)", err, out)
	}
	if strings.Contains(out, "host data") {
		t.Fatalf("host file was readable inside a strict sandbox: %q", out)
	}
	if !strings.Contains(out, "exit=1") {
		t.Fatalf("expected the read to fail, got %q", out)
	}
}

// The system directories must still be there, or nothing runs.
func TestStrictSandboxKeepsSystemPathsReadOnly(t *testing.T) {
	requireNamespaces(t)

	cfg := sandboxCfg(t, config.SandboxStrict)
	out, err := runSandboxed(t, cfg,
		"test -x /bin/sh && echo shell-ok; touch /usr/tasch-probe 2>&1 || echo usr-readonly", nil)
	if err != nil {
		t.Fatalf("job failed: %v (output %q)", err, out)
	}
	if !strings.Contains(out, "shell-ok") {
		t.Fatalf("no usable shell inside the sandbox: %q", out)
	}
	if !strings.Contains(out, "usr-readonly") {
		t.Fatalf("/usr was writable inside a strict sandbox: %q", out)
	}
}

// A strict job gets one writable place, and what it writes there is on the host — that is where
// results land.
func TestStrictSandboxWorkdirIsWritableAndMapped(t *testing.T) {
	requireNamespaces(t)

	cfg := sandboxCfg(t, config.SandboxStrict)
	useTestHelper(t)

	sb, err := newSandbox(cfg, "workdir-test", nil)
	if err != nil {
		t.Fatalf("newSandbox: %v", err)
	}
	defer func() { _ = sb.Close() }()

	if sb.Workdir() != sandboxWorkdir {
		t.Fatalf("strict workdir = %q, want %q", sb.Workdir(), sandboxWorkdir)
	}

	env := append(os.Environ(), sandboxHelperEnv+"=1")
	cmd, err := prepareCommand(context.Background(), "pwd; echo produced > result.txt", env, nil, sb)
	if err != nil {
		t.Fatalf("prepareCommand: %v", err)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil {
		t.Fatalf("job failed: %v (stdout %q, stderr %q)", runErr, stdout.String(), stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, sandboxWorkdir) {
		t.Fatalf("job did not start in %s: %q", sandboxWorkdir, out)
	}

	onHost := filepath.Join(sb.HostScratch(), "result.txt")
	data, err := os.ReadFile(onHost)
	if err != nil {
		t.Fatalf("what the job wrote did not reach the host scratch: %v", err)
	}
	if strings.TrimSpace(string(data)) != "produced" {
		t.Fatalf("host scratch holds %q", data)
	}
}

// The worker reads a job's exit status to decide success, retry and dead-lettering. Running
// through an init supervisor must not change it.
func TestSandboxPropagatesExitCode(t *testing.T) {
	requireNamespaces(t)

	cfg := sandboxCfg(t, config.SandboxPrivate)
	_, err := runSandboxed(t, cfg, "exit 42", nil)
	var exitErr *exec.ExitError
	if !asExitError(err, &exitErr) {
		t.Fatalf("expected an exit error, got %v", err)
	}
	if exitErr.ExitCode() != 42 {
		t.Fatalf("exit code = %d, want 42", exitErr.ExitCode())
	}
}

// Cancelling a job must still kill it. Inside a PID namespace this is not automatic: PID 1
// ignores signals it has no handler for, so the init supervisor has to forward them.
func TestSandboxCancelKillsJob(t *testing.T) {
	requireNamespaces(t)

	cfg := sandboxCfg(t, config.SandboxPrivate)
	useTestHelper(t)

	sb, err := newSandbox(cfg, "cancel-test", nil)
	if err != nil {
		t.Fatalf("newSandbox: %v", err)
	}
	defer func() { _ = sb.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	env := append(os.Environ(), sandboxHelperEnv+"=1")
	cmd, err := prepareCommand(ctx, "sleep 300", env, nil, sb)
	if err != nil {
		t.Fatalf("prepareCommand: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	cancel()

	select {
	case <-done:
	case <-time.After(processGroupGrace + 10*time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("a cancelled job inside a sandbox did not die")
	}
}

// Isolation must never fail open. If it is configured and cannot be provided, the job has to be
// rejected rather than run with the account's whole filesystem in reach.
func TestSandboxOffReturnsNoSandbox(t *testing.T) {
	cfg := sandboxCfg(t, config.SandboxNone)
	sb, err := newSandbox(cfg, "off", nil)
	if err != nil {
		t.Fatalf("newSandbox: %v", err)
	}
	if sb != nil {
		t.Fatal("sandbox.mode none must not create a sandbox")
	}
}

// A job that can write cgroupfs can raise its own memory.max and undo every limit the
// scheduler set for it, so the sandbox has to keep it out of reach in both modes.
func TestSandboxHidesCgroupfs(t *testing.T) {
	requireNamespaces(t)

	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		t.Skip("no cgroup v2 on this host")
	}

	for _, mode := range []string{config.SandboxPrivate, config.SandboxStrict} {
		t.Run(mode, func(t *testing.T) {
			cfg := sandboxCfg(t, mode)
			out, err := runSandboxed(t, cfg, "ls /sys/fs/cgroup | wc -l", nil)
			if err != nil {
				t.Fatalf("job failed: %v (output %q)", err, out)
			}
			if got := strings.TrimSpace(lastLine(out)); got != "0" {
				t.Fatalf("cgroupfs was visible inside the sandbox (%s entries); full output %q", got, out)
			}
		})
	}
}

// The two confinements have to compose: a job must start already inside both its cgroup and
// its namespaces, from the same clone. Applying one at a time would leave a window.
func TestSandboxWorksWithCgroup(t *testing.T) {
	requireNamespaces(t)
	if !cgroupsSupported() {
		t.Skipf("cgroups unavailable here: %s", cgroupUnavailableReason())
	}
	useTestHelper(t)

	cg, err := newJobCgroup("sandbox-cgroup-test", 1, 64, 64)
	if err != nil {
		t.Skipf("cannot create a job cgroup here: %v", err)
	}
	defer func() { _ = cg.Close() }()

	cfg := sandboxCfg(t, config.SandboxPrivate)
	sb, err := newSandbox(cfg, "sandbox-cgroup-test", nil)
	if err != nil {
		t.Fatalf("newSandbox: %v", err)
	}
	defer func() { _ = sb.Close() }()

	env := append(os.Environ(), sandboxHelperEnv+"=1")
	cmd, err := prepareCommand(context.Background(), "echo confined", env, cg, sb)
	if err != nil {
		t.Fatalf("prepareCommand: %v", err)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("a job confined by both a cgroup and namespaces failed: %v (stdout %q, stderr %q)",
			err, stdout.String(), stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "confined") {
		t.Fatalf("job output %q", out)
	}
}

// GPU device nodes are exposed only when the master pinned devices to the job, which it signals
// through the environment. A CPU job must not find the accelerators.
func TestStrictSandboxExposesGPUsOnlyWhenPinned(t *testing.T) {
	requireNamespaces(t)

	cfg := sandboxCfg(t, config.SandboxStrict)
	useTestHelper(t)

	plain, err := newSandbox(cfg, "gpu-none", nil)
	if err != nil {
		t.Fatalf("newSandbox: %v", err)
	}
	defer func() { _ = plain.Close() }()
	if plain.spec.GPUDevices {
		t.Fatal("a job with no device pinning asked for GPU device nodes")
	}

	pinned, err := newSandbox(cfg, "gpu-pinned", map[string]string{"CUDA_VISIBLE_DEVICES": "1"})
	if err != nil {
		t.Fatalf("newSandbox: %v", err)
	}
	defer func() { _ = pinned.Close() }()
	if !pinned.spec.GPUDevices {
		t.Fatal("a job pinned to a GPU was not given the device nodes to use it")
	}
}

// lastLine returns the final non-empty line of output, so a warning printed by the helper does
// not shift what a test is reading.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return lines[len(lines)-1]
}

// Strict mode ignored masked_paths entirely, so a path an operator had asked to hide was readable
// whenever it sat under something bound into the sandbox.
func TestStrictSandboxAppliesMaskedPaths(t *testing.T) {
	requireNamespaces(t)

	shared := dirOutsideTmp(t)
	hidden := filepath.Join(shared, "private")
	if err := os.Mkdir(hidden, 0700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(shared, "data"):  "shared-data",
		filepath.Join(hidden, "token"): "super-secret-token",
		filepath.Join(shared, "key"):   "super-secret-key",
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A masked path that is a symlink has to hide what it points at.
	link := filepath.Join(shared, "link")
	if err := os.Symlink(filepath.Join(shared, "key"), link); err != nil {
		t.Fatal(err)
	}

	cfg := sandboxCfg(t, config.SandboxStrict)
	cfg.Sandbox.WritablePaths = []string{shared}
	cfg.Sandbox.MaskedPaths = []string{hidden, link}
	out, err := runSandboxed(t, cfg, "cat "+shared+"/data "+hidden+"/token "+shared+"/key 2>&1; true", nil)
	if err != nil {
		t.Fatalf("job failed to run: %v (output %q)", err, out)
	}
	if !strings.Contains(out, "shared-data") {
		t.Errorf("the writable path itself is gone: %q", out)
	}
	if strings.Contains(out, "super-secret") {
		t.Errorf("a masked path was readable in strict mode: %q", out)
	}
}

// The files the config names as credentials are hidden without anyone listing them.
func TestSandboxHidesConfiguredCredentials(t *testing.T) {
	requireNamespaces(t)
	for _, mode := range []string{config.SandboxPrivate, config.SandboxStrict} {
		t.Run(mode, func(t *testing.T) {
			dir := dirOutsideTmp(t)
			cfg := sandboxCfg(t, mode)
			cfg.Sandbox.WritablePaths = []string{dir}
			cfg.TLS.KeyFile = filepath.Join(dir, "tls.key")
			cfg.Gossip.KeyFile = filepath.Join(dir, "gossip.key")
			cfg.Auth.PrincipalsFile = filepath.Join(dir, "principals.yaml")
			for _, f := range []string{cfg.TLS.KeyFile, cfg.Gossip.KeyFile, cfg.Auth.PrincipalsFile} {
				if err := os.WriteFile(f, []byte("super-secret"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runSandboxed(t, cfg, "cat "+dir+"/* 2>&1; echo done", nil)
			if err != nil || !strings.Contains(out, "done") {
				t.Fatalf("job failed to run: %v (output %q)", err, out)
			}
			if strings.Contains(out, "super-secret") {
				t.Errorf("a credential file was readable: %q", out)
			}
		})
	}
}

// Binding the whole of /etc put /etc/tasch, and every other service's configuration, in front of
// the job. Only what a shell, a resolver and a TLS client read is bound now.
func TestStrictSandboxBindsOnlyTheEtcAJobNeeds(t *testing.T) {
	requireNamespaces(t)
	cfg := sandboxCfg(t, config.SandboxStrict)
	out, err := runSandboxed(t, cfg,
		"test -r /etc/passwd && echo passwd-ok; test -e /etc/shadow && echo shadow-visible; "+
			"test -e /etc/fstab && echo fstab-visible; test -e /etc/tasch && echo tasch-visible; "+
			"test -s /etc/resolv.conf && echo resolv-ok; true", nil)
	if err != nil {
		t.Fatalf("job failed to run: %v (output %q)", err, out)
	}
	if !strings.Contains(out, "passwd-ok") {
		t.Errorf("/etc/passwd is missing: %q", out)
	}
	if strings.Contains(out, "visible") {
		t.Errorf("more of /etc than a job needs is exposed: %q", out)
	}
	if info, statErr := os.Stat("/etc/resolv.conf"); statErr == nil && info.Size() > 0 && !strings.Contains(out, "resolv-ok") {
		t.Errorf("the job cannot resolve names: %q", out)
	}
}

// dirOutsideTmp is t.TempDir for a test that binds the directory into a sandbox: both modes mount
// a private /tmp, which would hide the directory and make any "is it hidden" assertion pass.
func dirOutsideTmp(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", "tasch-sandbox-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// skipSandbox skips a test where no sandbox can be built, unless TASCH_REQUIRE_SANDBOX is set. CI
// sets it, because a skip there goes unnoticed.
func skipSandbox(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("TASCH_REQUIRE_SANDBOX") != "" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

// A job runs as uid 0 of its own namespace. With its capabilities it could simply unmount what
// hides the daemon's credentials from it.
func TestSandboxedJobCannotRemoveMasks(t *testing.T) {
	requireNamespaces(t)
	dir := dirOutsideTmp(t)
	key := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(key, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{config.SandboxPrivate, config.SandboxStrict} {
		t.Run(mode, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Sandbox.Mode = mode
			cfg.Sandbox.ScratchDir = t.TempDir()
			cfg.Sandbox.WritablePaths = []string{dir}
			cfg.TLS.KeyFile = key
			out, _ := runSandboxed(t, cfg, "umount "+key+"; cat "+key+
				"; unshare -Urm sh -c 'umount "+key+"; cat "+key+"'; grep CapEff /proc/self/status; touch "+dir+"/w && echo writable", nil)
			if strings.Contains(out, "TOP-SECRET") {
				t.Errorf("the job read the key after unmounting its mask:\n%s", out)
			}
			if !strings.Contains(out, "CapEff:\t0000000000000000") {
				t.Errorf("the job still holds capabilities:\n%s", out)
			}
			if !strings.Contains(out, "writable") {
				t.Errorf("the job can no longer write to its own paths:\n%s", out)
			}
		})
	}
}

// A path bound through a symlink appears in the sandbox under the link's name.
func TestStrictSandboxMasksThroughSymlinkedBinds(t *testing.T) {
	requireNamespaces(t)
	dir := dirOutsideTmp(t)
	real, alias := filepath.Join(dir, "real"), filepath.Join(dir, "alias")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "tls.key"), []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, named := range []string{real, alias} {
		cfg := config.DefaultConfig()
		cfg.Sandbox.Mode = config.SandboxStrict
		cfg.Sandbox.ScratchDir = t.TempDir()
		cfg.Sandbox.WritablePaths = []string{alias}
		cfg.TLS.KeyFile = filepath.Join(named, "tls.key")
		out, _ := runSandboxed(t, cfg, "ls "+alias+"; cat "+alias+"/tls.key", nil)
		if strings.Contains(out, "TOP-SECRET") {
			t.Errorf("key configured as %s was readable through the alias", cfg.TLS.KeyFile)
		}
		if !strings.Contains(out, "tls.key") {
			t.Errorf("the alias was not bound at all: %s", out)
		}
	}
}

func TestSandboxHidesTheRaftDirectory(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.HA.DataDir = "/srv/raft"
	if !slices.Contains(credentialPaths(cfg), "/srv/raft") {
		t.Error("ha.data_dir holds every job's environment and is not masked")
	}
}
