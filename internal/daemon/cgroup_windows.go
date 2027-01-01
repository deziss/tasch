//go:build windows

package daemon

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Resource limits on Windows are enforced by job objects, the kernel equivalent of a cgroup: a
// flat set of processes the kernel tracks, confines and can kill as a unit.
//
// Membership is maintained by the kernel and inherited by every child at creation, so - unlike a
// parent-child walk of the process tree - nothing escapes it by being reparented. That is what
// makes a walltime cancel or a worker shutdown reclaim the whole tree, including a backgrounded
// trainer whose launcher already exited, which is the leak taskkill /T leaves behind.
//
// What cannot be enforced:
//
//   - There is no OOM killer. Reaching the memory ceiling makes an allocation fail inside the job
//     rather than killing it, so the job dies with whatever error its own program reports.
//   - CPU is capped as a percentage of the machine, not as whole cores.
//   - There is no per-job process table, so the process ceiling is a creation-time refusal.

const (
	cpuRateControlEnable  = 0x00000001
	cpuRateControlHardCap = 0x00000004
	cpuRateWholeMachine   = 10000 // CpuRate counts hundredths of a percent

	// jobObjectBasicProcessIDList is the JOBINFOCLASS value for the job's member list. x/sys does
	// not name it.
	jobObjectBasicProcessIDList = 3

	// processRightsForJobAssignment is what AssignProcessToJobObject needs on a process handle:
	// SET_QUOTA to charge the job memory limits, TERMINATE so the job can be torn down.
	processRightsForJobAssignment = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE

	// threadRightsForResume is what resuming the primary thread of a suspended process needs.
	threadRightsForResume = windows.THREAD_SUSPEND_RESUME
)

// jobObjectCPURateControlInformation mirrors JOBOBJECT_CPU_RATE_CONTROL_INFORMATION, which
// x/sys/windows does not declare. The C union is four bytes wide, so only the member used here is
// modelled.
type jobObjectCPURateControlInformation struct {
	ControlFlags uint32
	MaxCPURate   uint32
}

// jobObjectProcessIDList mirrors JOBOBJECT_BASIC_PROCESS_ID_LIST.
//
// NumberOfAssignedProcesses is the kernel's own count of the job's live members, which is what the
// process ceiling is checked against. x/sys does not declare this type, and the accounting class
// (JobObjectBasicAccountingInformation) is a poor fit anyway: its process count is cumulative since
// job creation and its size has changed between Windows releases, so a query built from the public
// headers is refused on some of them.
type jobObjectProcessIDList struct {
	NumberOfAssignedProcesses uint32
	NumberOfProcessIDsInList  uint32
	// ProcessIdList is a variable-length array of DWORD_PTR starting here; the placeholder below
	// only carries the alignment the header needs.
	ProcessIDList uintptr
}

// jobObjectProcessIDListSize is the size of the fixed part of the struct. A buffer smaller than the
// full list makes the query return ERROR_MORE_DATA with the header still populated, which is how the
// count is read without guessing how many members a job might have.
const jobObjectProcessIDListSize = unsafe.Sizeof(jobObjectProcessIDList{})

// jobCgroup is a Windows job object. The type name is shared with the Linux and portable
// implementations so the worker job loop reads the same on every platform.
type jobCgroup struct {
	job windows.Handle

	// cpuCapPct is the percentage of the machine the job may use, 0 when uncapped. A job object
	// reports its limits but not the reservation that produced them, and the worker logs what was
	// actually applied.
	cpuCapPct uint32

	// limits records what was enforced and what was refused, so the worker logs the truth about a
	// job rather than the request.
	limits []string
}

// limitMechanism names the enforcement layer for the worker startup log.
func limitMechanism() string { return "Windows Job Objects" }

// cgroupsSupported reports whether resource limits can be enforced here. Job objects exist on
// every supported Windows edition, including Server Core and Nano.
func cgroupsSupported() bool { return true }

// cgroupUnavailableReason explains why limits cannot be enforced. There is no such case on
// Windows, so this is only reached if a job object could not be created at all.
func cgroupUnavailableReason() string {
	return "could not create a Windows job object"
}

// newJobCgroup creates a job object confining one job to its reservation.
//
// Unlike the Linux implementation this never delegates a subtree: the job object is created empty
// and each process joins it before its first instruction runs, so a job is never scheduled while
// unconfined.
func newJobCgroup(jobID string, cpus, memMB, maxPIDs int) (*jobCgroup, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}

	c := &jobCgroup{job: job}
	if err := c.setLimits(cpus, memMB, maxPIDs); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	return c, nil
}

// setLimits applies the reservation. KILL_ON_JOB_CLOSE is set unconditionally, even when the job
// reserves nothing, because it is what guarantees a job tree dies with the worker instead of
// outliving it.
func (c *jobCgroup) setLimits(cpus, memMB, maxPIDs int) error {
	if c.job == 0 {
		return fmt.Errorf("job object is closed")
	}

	lim := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	flags := uint32(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
	c.limits = append(c.limits, "kill-with-worker")

	if memMB > 0 {
		memBytes := uintptr(memMB) * 1024 * 1024
		// Both ceilings are set to the reservation. JobMemoryLimit is the total, matching
		// memory.max on Linux; ProcessMemoryLimit stops one process inside the job from consuming
		// the whole reservation before the job-wide limit is ever the constraint.
		lim.ProcessMemoryLimit = memBytes
		lim.JobMemoryLimit = memBytes
		flags |= windows.JOB_OBJECT_LIMIT_PROCESS_MEMORY | windows.JOB_OBJECT_LIMIT_JOB_MEMORY
		c.limits = append(c.limits, "mem<="+strconv.Itoa(memMB)+"MB")
	}

	if maxPIDs > 0 {
		// The count includes the process being created, so a job at its ceiling cannot spawn
		// another member: CreateProcess fails inside the job instead of the machine filling up.
		lim.BasicLimitInformation.ActiveProcessLimit = uint32(maxPIDs)
		flags |= windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS
		c.limits = append(c.limits, "pids<="+strconv.Itoa(maxPIDs))
	}

	lim.BasicLimitInformation.LimitFlags = flags
	_, err := windows.SetInformationJobObject(c.job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&lim)), uint32(unsafe.Sizeof(lim)))
	if err != nil {
		return fmt.Errorf("SetInformationJobObject: %w", err)
	}

	if cpus > 0 {
		c.applyCPUCap(cpus)
	}
	return nil
}

// applyCPUCap converts a whole-core reservation into a percentage hard cap of this machine.
//
// A failure here is deliberately not fatal. CPU rate control is unavailable on some SKUs and under
// some virtualisation setups, and a worker that cannot throttle must still be able to run work,
// which is the same rule the cgroup layer follows.
func (c *jobCgroup) applyCPUCap(cpus int) {
	cores := runtime.NumCPU()
	if cores < 1 {
		cores = 1
	}
	// Reserving more cores than the machine has is how gang peers describe a shared allocation;
	// 100% is the only meaningful ceiling. 0 is not a valid rate.
	maxRate := min(max(cpus*cpuRateWholeMachine/cores, 1), cpuRateWholeMachine)

	rate := jobObjectCPURateControlInformation{
		ControlFlags: cpuRateControlEnable | cpuRateControlHardCap,
		MaxCPURate:   uint32(maxRate),
	}
	_, err := windows.SetInformationJobObject(c.job, windows.JobObjectCpuRateControlInformation,
		uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate)))
	if err != nil {
		c.limits = append(c.limits, fmt.Sprintf("cpu<=unthrottled (%v)", err))
		return
	}
	pct := max(maxRate/100, 1)
	c.cpuCapPct = uint32(pct)
	c.limits = append(c.limits, fmt.Sprintf("cpu<=%d%%", pct))
}

// limitsDescription reports what this job is actually confined to, for the worker log.
func (c *jobCgroup) limitsDescription() string {
	if c == nil || len(c.limits) == 0 {
		return "unconfined"
	}
	return strings.Join(c.limits, " ")
}

// attach joins a suspended process to the job.
//
// The process has to be created suspended and joined to the job before anything of it runs; joining
// after the first instruction would leave a window in which the job runs unconfined and unaccounted
// for, and in practice that window is where a fork bomb lives. buildCommand sets CREATE_SUSPENDED,
// and startConfined calls this between Start and resume so the flag and the assignment cannot drift
// apart.
func (c *jobCgroup) attach(pid int) error {
	if c == nil || c.job == 0 {
		return fmt.Errorf("job object is closed")
	}
	h, err := windows.OpenProcess(processRightsForJobAssignment, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("OpenProcess(%d): %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	if err := windows.AssignProcessToJobObject(c.job, h); err != nil {
		return fmt.Errorf("AssignProcessToJobObject(pid %d): %w", pid, err)
	}
	return nil
}

// activeProcesses asks the kernel how many live processes belong to the job.
//
// The buffer only has to be big enough for the fixed header. When a job has more members than the
// buffer can list, the query reports ERROR_MORE_DATA with that header still filled in, so the count
// is exact without the caller having to guess a size and loop.
func (c *jobCgroup) activeProcesses() (int, error) {
	if c == nil || c.job == 0 {
		return 0, fmt.Errorf("job object is closed")
	}
	var info jobObjectProcessIDList
	err := windows.QueryInformationJobObject(c.job, jobObjectBasicProcessIDList,
		uintptr(unsafe.Pointer(&info)), uint32(jobObjectProcessIDListSize), nil)
	if errors.Is(err, windows.ERROR_MORE_DATA) {
		// Expected whenever the job has more members than the buffer can hold; the header still
		// carries the real count.
		return int(info.NumberOfAssignedProcesses), nil
	}
	if err != nil {
		return 0, fmt.Errorf("querying job membership: %w", err)
	}
	return int(info.NumberOfAssignedProcesses), nil
}

// PeakMemoryBytes is the job high-water mark. On Windows this is the only signal that a job
// pressed against its memory ceiling, since exceeding it fails an allocation rather than killing
// the job.
func (c *jobCgroup) PeakMemoryBytes() int64 {
	if c == nil || c.job == 0 {
		return 0
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	err := windows.QueryInformationJobObject(c.job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	if err != nil {
		return 0
	}
	return int64(info.PeakJobMemoryUsed)
}

// WasOOMKilled is always false: Windows has no job-wide OOM killer. Reporting a false positive
// here would replace a job own accurate error with a wrong diagnosis, so the honest answer is that
// Tasch cannot know.
func (c *jobCgroup) WasOOMKilled() bool { return false }

// terminate kills every process in the job, whatever its depth or parentage, and reports whether
// the kernel accepted the request.
func (c *jobCgroup) terminate() bool {
	if c == nil || c.job == 0 {
		return false
	}
	return windows.TerminateJobObject(c.job, 1) == nil
}

// Close releases the job object.
//
// Because KILL_ON_JOB_CLOSE is always set, closing the handle tears down any member still alive.
// That is the safety net for a worker that exits or crashes mid-job: the kernel reclaims the job
// whole tree, so no work is left holding a GPU the scheduler has already reassigned.
func (c *jobCgroup) Close() error {
	if c == nil || c.job == 0 {
		return nil
	}
	h := c.job
	c.job = 0
	if err := windows.CloseHandle(h); err != nil {
		return fmt.Errorf("CloseHandle(job): %w", err)
	}
	return nil
}

// resumeProcessThreads lets a process created suspended start executing.
//
// The exec package creates the process for Tasch and does not hand back the primary thread handle,
// so the process threads are enumerated and resumed. CREATE_SUSPENDED suspends only the primary
// thread, so in the normal case exactly one handle is resumed; resuming a thread that was never
// suspended is a no-op the kernel allows.
func resumeProcessThreads(pid int) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, uint32(pid))
	if err != nil {
		return fmt.Errorf("CreateToolhelp32Snapshot: %w", err)
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))

	resumed := 0
	for err := windows.Thread32First(snap, &entry); err == nil; err = windows.Thread32Next(snap, &entry) {
		if int(entry.OwnerProcessID) != pid {
			continue
		}
		th, err := windows.OpenThread(threadRightsForResume, false, entry.ThreadID)
		if err != nil {
			return fmt.Errorf("OpenThread(%d): %w", entry.ThreadID, err)
		}
		_, err = windows.ResumeThread(th)
		closeErr := windows.CloseHandle(th)
		if err != nil {
			return fmt.Errorf("ResumeThread(%d): %w", entry.ThreadID, err)
		}
		if closeErr != nil {
			return fmt.Errorf("closing thread handle: %w", closeErr)
		}
		resumed++
	}
	if resumed == 0 {
		return fmt.Errorf("process %d has no enumerable threads to resume", pid)
	}
	return nil
}
