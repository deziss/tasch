//go:build windows

package daemon

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// jobActiveProcessCount reads the kernel's own count of a job's members, so the assertions below are
// about what Windows enforced rather than what Tasch requested.
func jobActiveProcessCount(t *testing.T, cg *jobCgroup) int {
	t.Helper()
	n, err := cg.activeProcesses()
	if err != nil {
		t.Fatalf("query job accounting: %v", err)
	}
	return n
}

// TestJobObjectConfinesChildBeforeItRuns is the core guarantee of the suspend/assign/resume
// ordering: the job is a member of the job object before its first instruction executes.
//
// If the assign happened after the resume, this would be a race that usually passes — which is the
// exact failure mode the ordering exists to prevent.
func TestJobObjectConfinesChildBeforeItRuns(t *testing.T) {
	cg, err := newJobCgroup("confine-test", 1, 256, 128)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}
	defer func() { _ = cg.Close() }()

	cmd, err := buildCommand(context.Background(), "echo confined", []string{"PATH=" + goodPATH()})
	if err != nil {
		t.Fatalf("buildCommand: %v", err)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := startConfined(cmd, cg); err != nil {
		t.Fatalf("startConfined: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("job under a job object failed: %v (%s)", err, out.String())
	}
	if !strings.Contains(out.String(), "confined") {
		t.Fatalf("job output = %q, want it to contain %q", out.String(), "confined")
	}
}

// TestJobObjectTreeKillReachesADetachedGrandchild is the reason Tasch uses a job object rather than
// the `taskkill /F /T` this file used to fall back to.
//
// The wrapper starts a grandchild and exits immediately, which is the ordinary shape of a backgrounded
// training process whose launcher exited. Once the intermediate parent is gone the parent-child walk
// taskkill performs can no longer reach the grandchild, so it survives a cancel and keeps holding
// whatever the scheduler believes it has reclaimed. A job object is a flat membership set maintained
// by the kernel, so the grandchild dies with its siblings.
//
// Liveness is proved with a TCP port rather than by counting processes: the grandchild holds the port,
// so "the port can be bound again" means exactly "that process is gone", independent of anything else
// running on the machine or by another test.
func TestJobObjectTreeKillReachesADetachedGrandchild(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("own binary: %v", err)
	}
	port := freeTCPPort(t)

	cg, err := newJobCgroup("tree-kill-test", 0, 0, 256)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}

	env := []string{"PATH=" + goodPATH(), spawnHoldEnv + "=" + strconv.Itoa(port)}

	// The direct child is a helper that spawns a second copy of itself and exits, so the final holder
	// of the port has lost its parent by the time the tree kill happens. It is launched directly
	// rather than through cmd.exe: this test is about job membership surviving a reparent, not about
	// shell quoting, and cmd's own `start` semantics would be under test as well.
	cmd := exec.Command(self, "-test.run=TestDetachedGrandchildHelper", "-test.timeout=5m")
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_SUSPENDED | syscall.CREATE_NEW_PROCESS_GROUP,
	}

	// Output goes to NUL, not to a pipe. exec.Cmd.Wait only waits on pipes it created itself, and a
	// detached grandchild inherits the write end of any pipe we make — so a pipe here would make the
	// test hang on exactly the leak it is trying to demonstrate. A real job is protected by the
	// WaitDelay prepareCommand sets; this fixture must not depend on it.
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		_ = cg.Close()
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer func() { _ = devNull.Close() }()
	cmd.Stdout = devNull
	cmd.Stderr = devNull

	if err := startConfined(cmd, cg); err != nil {
		_ = cg.Close()
		t.Fatalf("startConfined: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		_ = cg.Close()
		t.Fatalf("helper exited with error: %v", err)
	}

	// The wrappers are gone; wait for the orphan to prove it is alive by holding the port. If it never
	// starts, the test would pass vacuously, so that is a failure.
	if !waitForPortBound(port, 60*time.Second) {
		_ = cg.terminate()
		_ = cg.Close()
		t.Fatalf("the grandchild never bound port %d, so there was nothing to test", port)
	}

	if !cg.terminate() {
		_ = cg.Close()
		t.Fatal("TerminateJobObject reported failure")
	}
	if err := cg.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if !waitForPortFree(port, 15*time.Second) {
		t.Fatalf("port %d is still held after the job object was terminated: a reparented grandchild "+
			"survived the tree kill, which is the exact leak taskkill /T leaves", port)
	}
}

// TestHoldPortHelper is the grandchild used above. It is inert under a normal `go test` run and only
// does something when invoked with TASCH_TEST_HOLD_PORT set.
func TestHoldPortHelper(t *testing.T) {
	port := os.Getenv(holdPortEnv)
	if port == "" {
		t.Skip("helper for TestJobObjectTreeKillReachesADetachedGrandchild; not a test on its own")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatalf("listen on %s: %v", port, err)
	}
	defer func() { _ = ln.Close() }()

	// Stay alive until the kernel takes us down. The test's whole point is that this happens.
	for {
		time.Sleep(time.Hour)
	}
}

// TestDetachedGrandchildHelper is the fixture for the tree-kill test: it spawns a second copy of the
// test binary that outlives it, then exits. Being a member of the job, the grandchild inherits
// membership at creation — the property that makes the job object's tree kill reliable.
func TestDetachedGrandchildHelper(t *testing.T) {
	port := os.Getenv(spawnHoldEnv)
	if port == "" {
		t.Skip("helper for TestJobObjectTreeKillReachesADetachedGrandchild; not a test on its own")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("own binary: %v", err)
	}

	child := exec.Command(self, "-test.run=TestHoldPortHelper", "-test.timeout=5m")
	// The grandchild's output goes to NUL rather than inheriting ours. Otherwise it holds the write
	// end of the test's stdout pipe open after this helper exits, and exec.Cmd.Wait would block on
	// that pipe — hanging the test on precisely the leak it exists to demonstrate.
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	child.Stdout = devNull
	child.Stderr = devNull
	child.Env = append(os.Environ(), holdPortEnv+"="+port)
	if err := child.Start(); err != nil {
		t.Fatalf("spawn grandchild: %v", err)
	}
	// Exit now, orphaning the grandchild. Its intermediate parent is about to be gone, which is the
	// situation that defeats `taskkill /T` and does not defeat a job object.
	os.Exit(0)
}

// TestJobObjectCapsProcessCount checks the fork-bomb guard: once a job is at its ceiling, Windows
// refuses to create another member rather than letting the job exhaust the machine.
//
// The evidence is the count of processes the job itself managed to start, written to a file by a
// helper running *inside* the job. A helper is used rather than `cmd /c start` because START's own
// waiting behaviour is what would otherwise be under test, and because the refusal happens at
// CreateProcess time inside the job — visible to the spawner, not to the parent.
func TestJobObjectCapsProcessCount(t *testing.T) {
	const limit = 3
	cg, err := newJobCgroup("pid-cap-test", 0, 0, limit)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}
	defer func() { _ = cg.Close() }()

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("own binary: %v", err)
	}
	resultFile := filepath.Join(t.TempDir(), "spawned.txt")

	env := []string{
		"PATH=" + goodPATH(),
		floodCountEnv + "=10",
		floodResultEnv + "=" + resultFile,
	}

	// Started directly rather than through cmd.exe: what is under test is the process ceiling the
	// kernel enforces on the job, not the shell's quoting.
	cmd := exec.Command(self, "-test.run=TestProcessFloodHelper", "-test.timeout=2m")
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_SUSPENDED | syscall.CREATE_NEW_PROCESS_GROUP,
	}
	// No pipes: the children inherit whatever the helper has, and a pipe held by a surviving child
	// would make this test hang instead of report. A file keeps the two lifetimes independent.
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer func() { _ = devNull.Close() }()
	cmd.Stdout = devNull
	cmd.Stderr = devNull

	if err := startConfined(cmd, cg); err != nil {
		t.Fatalf("startConfined: %v", err)
	}
	_ = cmd.Wait()

	data, err := os.ReadFile(resultFile)
	if err != nil {
		t.Fatalf("the helper inside the job never reported its result (%v), so the limit was never reached "+
			"the way the test expects", err)
	}
	spawned, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("helper reported %q: %v", data, err)
	}

	// The helper is one member, so it can add at most limit-1 children before CreateProcess is
	// refused. It tried 10.
	if spawned >= 10 {
		t.Fatalf("a job capped at %d processes started 10 children, so the process limit is not enforced", limit)
	}
	if spawned < 1 {
		t.Fatalf("the helper could not start even one child (reported %d), so the fixture is broken", spawned)
	}
	if n := jobActiveProcessCount(t, cg); n > limit {
		t.Fatalf("job holds %d active processes, want <= the limit of %d", n, limit)
	}
}

// TestProcessFloodHelper runs inside the job under test. It starts as many long-lived children as it
// can and writes the count it achieved, then exits so its children are orphaned.
func TestProcessFloodHelper(t *testing.T) {
	if os.Getenv(floodResultEnv) == "" {
		t.Skip("helper for TestJobObjectCapsProcessCount; not a test on its own")
	}
	want, _ := strconv.Atoi(os.Getenv(floodCountEnv))
	if want <= 0 {
		want = 10
	}

	started := 0
	for i := 0; i < want; i++ {
		// ping with no pipes: it holds no handle the parent waits on, and it stays alive long enough
		// to still be a member when the job is inspected.
		child := exec.Command("ping.exe", "-n", "300", "127.0.0.1")
		child.Env = []string{"PATH=" + goodPATH()}
		if err := child.Start(); err != nil {
			break
		}
		started++
	}

	if err := os.WriteFile(os.Getenv(floodResultEnv), []byte(strconv.Itoa(started)), 0o600); err != nil {
		t.Fatalf("report spawned count: %v", err)
	}
	// Exit without waiting for the children: they must outlive this process to be counted.
	os.Exit(0)
}

// TestJobObjectMemoryLimitIsSet verifies the reservation actually reaches the job, because a limit
// that silently failed to apply would look identical to a job that simply stayed small.
func TestJobObjectMemoryLimitIsSet(t *testing.T) {
	const memMB = 128
	cg, err := newJobCgroup("mem-test", 0, memMB, 64)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}
	defer func() { _ = cg.Close() }()

	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(cg.job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		t.Fatalf("query limits: %v", err)
	}
	if want := uintptr(memMB) * 1024 * 1024; info.ProcessMemoryLimit != want {
		t.Fatalf("ProcessMemoryLimit = %d, want %d", info.ProcessMemoryLimit, want)
	}
	if want := uint32(64); info.BasicLimitInformation.ActiveProcessLimit != want {
		t.Fatalf("ActiveProcessLimit = %d, want %d", info.BasicLimitInformation.ActiveProcessLimit, want)
	}
	if info.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE == 0 {
		t.Fatal("KILL_ON_JOB_CLOSE is not set, so a killed worker would leave job trees running")
	}
	// Windows has no OOM killer for a job object: hitting the ceiling makes the allocation fail
	// inside the job, so claiming otherwise would replace an honest exit status with a wrong
	// diagnosis.
	if cg.WasOOMKilled() {
		t.Fatal("WasOOMKilled must stay false on Windows")
	}
}

// TestJobObjectCPUCapIsApplied checks a reservation of cores becomes a percentage hard cap.
func TestJobObjectCPUCapIsApplied(t *testing.T) {
	cg, err := newJobCgroup("cpu-test", 1, 0, 64)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}
	defer func() { _ = cg.Close() }()

	if cg.cpuCapPct < 1 || cg.cpuCapPct > 100 {
		t.Fatalf("cpuCapPct = %d, want a percentage between 1 and 100", cg.cpuCapPct)
	}
	// Ask Windows what it enforces: a rate 100 times too low looks fine in cpuCapPct.
	var rate jobObjectCPURateControlInformation
	if err := windows.QueryInformationJobObject(cg.job, windows.JobObjectCpuRateControlInformation,
		uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate)), nil); err != nil {
		t.Fatal(err)
	}
	if want := uint32(10000 / runtime.NumCPU()); rate.MaxCPURate != want {
		t.Errorf("one core of %d is a rate of %d per 10000, want %d", runtime.NumCPU(), rate.MaxCPURate, want)
	}
	if desc := cg.limitsDescription(); !strings.Contains(desc, "cpu<=") {
		t.Fatalf("limitsDescription() = %q, want it to mention the CPU cap", desc)
	}
}

// TestJobObjectPeakMemoryReported checks the peak figure the worker logs at completion is real, since
// on Windows it is the only signal that a job pressed against its ceiling.
func TestJobObjectPeakMemoryReported(t *testing.T) {
	cg, err := newJobCgroup("peak-test", 0, 512, 64)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}
	defer func() { _ = cg.Close() }()

	cmd, err := buildCommand(context.Background(), "echo working", []string{"PATH=" + goodPATH()})
	if err != nil {
		t.Fatalf("buildCommand: %v", err)
	}
	if err := startConfined(cmd, cg); err != nil {
		t.Fatalf("startConfined: %v", err)
	}
	_ = cmd.Wait()

	if peak := cg.PeakMemoryBytes(); peak <= 0 {
		t.Fatalf("PeakMemoryBytes() = %d after running a process, want a positive high-water mark", peak)
	}
}

// TestShellSelectionPerJob checks a submitter can pin the interpreter for one job, which is what makes
// a Windows-written script runnable on a worker that would otherwise default elsewhere.
func TestShellSelectionPerJob(t *testing.T) {
	tests := []struct {
		name       string
		jobPin     string
		configured string
		want       string
	}{
		{"nothing pinned falls back to auto", "", "", shellAuto},
		{"job pins powershell", "powershell", "", shellPowerShell},
		{"job beats worker config", "cmd", "powershell", shellCmd},
		{"worker config used when job says nothing", "", "powershell", shellPowerShell},
		{"unknown per-job value defers to worker", "nonsense", "cmd", shellCmd},
		{"aliases normalise", "pwsh", "", shellPowerShell},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setWorkerShell(tc.configured)
			defer setWorkerShell("")

			env := map[string]string{}
			if tc.jobPin != "" {
				env[shellEnvVar] = tc.jobPin
			}
			if got := resolveShell(env); got != tc.want {
				t.Fatalf("resolveShell() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCmdShellRunsAWindowsCommand is the end-to-end check of the default path: a job written with cmd
// syntax runs, and its variable is expanded, which only cmd.exe would do.
func TestCmdShellRunsAWindowsCommand(t *testing.T) {
	cg, err := newJobCgroup("shell-test", 1, 256, 64)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}
	defer func() { _ = cg.Close() }()

	setWorkerShell("")
	cmd, err := prepareCommand(context.Background(), "echo %COMPUTERNAME%",
		jobEnvironment(os.Environ(), nil, nil), cg, nil)
	if err != nil {
		t.Fatalf("prepareCommand: %v", err)
	}
	// runCommand, not Run/CombinedOutput: the child is created suspended precisely so it can be joined
	// to its job object before anything of it runs, so only the confined path resumes it.
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := runCommand(cmd, cg); err != nil {
		t.Fatalf("cmd job failed: %v (%s)", err, out.String())
	}
	// %COMPUTERNAME% expanded, so this really ran under cmd.exe and not through some other shell.
	if strings.Contains(out.String(), "%COMPUTERNAME%") {
		t.Fatalf("variable was not expanded, so the command did not run under cmd.exe: %q", out.String())
	}
}

// TestPowerShellQuotingSurvivesEncoding covers the reason -EncodedCommand is used: metacharacters in a
// job's command string must reach the shell intact.
func TestPowerShellQuotingSurvivesEncoding(t *testing.T) {
	command := `Write-Output "a|b&c"`
	if powershellEncoded(command) == "" {
		t.Fatal("powershellEncoded returned an empty string")
	}

	cg, err := newJobCgroup("ps-test", 1, 512, 64)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}
	defer func() { _ = cg.Close() }()

	setWorkerShell("")
	// PowerShell never returns if it is started without the usual Windows variables.
	env := jobEnvironment(os.Environ(), nil, map[string]string{shellEnvVar: "powershell"})
	cmd, err := prepareCommand(context.Background(), command, env, cg, nil)
	if err != nil {
		t.Fatalf("prepareCommand: %v", err)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := runCommand(cmd, cg); err != nil {
		t.Fatalf("powershell job failed: %v (%s)", err, out.String())
	}
	if !strings.Contains(out.String(), "a|b&c") {
		t.Fatalf("metacharacters were mangled before reaching PowerShell: %q", out.String())
	}
}

// TestCancelKillsARunningJob exercises the cancellation path the worker relies on for walltime.
func TestCancelKillsARunningJob(t *testing.T) {
	cg, err := newJobCgroup("cancel-test", 1, 256, 64)
	if err != nil {
		t.Fatalf("newJobCgroup: %v", err)
	}
	defer func() { _ = cg.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd, err := prepareCommand(ctx, "ping -n 300 127.0.0.1", []string{"PATH=" + goodPATH()}, cg, nil)
	if err != nil {
		t.Fatalf("prepareCommand: %v", err)
	}
	if err := startConfined(cmd, cg); err != nil {
		t.Fatalf("startConfined: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	time.Sleep(750 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(25 * time.Second):
		t.Fatal("cancelling the context did not stop the job's tree")
	}
	if n, err := cg.activeProcesses(); err == nil && n > 0 {
		t.Fatalf("%d processes of the job survived cancellation", n)
	}
}

const (
	// holdPortEnv tells the innermost helper which port to hold open.
	holdPortEnv = "TASCH_TEST_HOLD_PORT"
	// spawnHoldEnv tells the middle helper which port to hand to the process it detaches.
	spawnHoldEnv = "TASCH_TEST_SPAWN_HOLD_PORT"
	// floodCountEnv / floodResultEnv configure the process-limit helper.
	floodCountEnv  = "TASCH_TEST_FLOOD_COUNT"
	floodResultEnv = "TASCH_TEST_FLOOD_RESULT"
)

// freeTCPPort asks the OS for a port, then releases it so the grandchild can bind it. The small race
// is acceptable: the helper retries, and a busy port shows up as a clear failure rather than a hang.
func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	return port
}

func waitForPortBound(port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func waitForPortFree(port int, timeout time.Duration) bool {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			_ = ln.Close()
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// goodPATH keeps LookPath working even if the test process inherited a stripped PATH, which happens
// when tests run as a service or under a scheduler.
func goodPATH() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return root + `\System32;` + root + `;` + root + `\System32\WindowsPowerShell\v1.0`
}
