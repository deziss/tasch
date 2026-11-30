//go:build windows

package daemon

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// The x/sys service helpers open the SCM and the service with full access rights, which an ordinary
// account is denied. `tasch service status` and `tasch stop` have to work for someone sitting at a
// server console in a plain prompt, so the read-only paths below ask for the least privilege the SCM
// will accept instead of failing with "Access is denied".
const (
	scmConnectAccess         = 0x0001 // SC_MANAGER_CONNECT
	serviceQueryStatusAccess = 0x0004 // SERVICE_QUERY_STATUS
	serviceQueryConfigAccess = 0x0001 // SERVICE_QUERY_CONFIG
	serviceInfoTimeout       = 5      // SERVICE_CONFIG_TIMEOUT_INFO
	serviceInfoPreshutdown   = 7      // SERVICE_CONFIG_PRESHUTDOWN_INFO
	serviceNoServiceError    = 1060   // ERROR_SERVICE_DOES_NOT_EXIST
)

var (
	modadvapi32              = windows.NewLazySystemDLL("advapi32.dll")
	procOpenSCManagerW       = modadvapi32.NewProc("OpenSCManagerW")
	procOpenServiceW         = modadvapi32.NewProc("OpenServiceW")
	procQueryServiceStatusEx = modadvapi32.NewProc("QueryServiceStatusEx")
	procQueryServiceConfig2W = modadvapi32.NewProc("QueryServiceConfig2W")
)

// serviceStatusProcess is SERVICE_STATUS_PROCESS. svc.Status does not expose the process id, and
// `tasch service status` should print it, so the layout is mirrored here.
type serviceStatusProcess struct {
	State       uint32
	Controls    uint32
	Win32Exit   uint32
	ServiceExit uint32
	CheckPoint  uint32
	WaitHint    uint32
	Pid         uint32
	Flags       uint32
}

// queryServiceStatus reads a service's state and pid with query-only access, so it works unelevated.
// exists is false when the service is not registered at all.
func queryServiceStatus(name string) (state svc.State, pid uint32, exists bool, err error) {
	scm, err := openSCManager(scmConnectAccess)
	if err != nil {
		return 0, 0, false, err
	}
	defer func() { _ = windows.CloseHandle(scm) }()

	s, err := openService(scm, name, serviceQueryStatusAccess)
	if err != nil {
		if isServiceMissing(err) {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}
	defer func() { _ = windows.CloseHandle(s) }()

	var ssp serviceStatusProcess
	var needed uint32
	r, _, callErr := procQueryServiceStatusEx.Call(uintptr(s), uintptr(unsafe.Pointer(&ssp)),
		unsafe.Sizeof(ssp), uintptr(unsafe.Pointer(&needed)))
	if r == 0 {
		return 0, 0, true, callErr
	}
	return svc.State(ssp.State), ssp.Pid, true, nil
}

func openSCManager(access uint32) (windows.Handle, error) {
	r, _, err := procOpenSCManagerW.Call(0, 0, uintptr(access))
	if r == 0 {
		if err == syscall.Errno(0) {
			err = syscall.EACCES
		}
		return 0, fmt.Errorf("cannot reach the service control manager: %w", err)
	}
	return windows.Handle(r), nil
}

func openService(scm windows.Handle, name string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	r, _, callErr := procOpenServiceW.Call(uintptr(scm), uintptr(unsafe.Pointer(p)), uintptr(access))
	if r == 0 {
		return 0, callErr
	}
	return windows.Handle(r), nil
}

func isServiceMissing(err error) bool {
	var errno syscall.Errno
	if !asErrno(err, &errno) {
		return false
	}
	return errno == syscall.Errno(serviceNoServiceError)
}

func asErrno(err error, target *syscall.Errno) bool {
	for err != nil {
		if e, ok := err.(syscall.Errno); ok {
			*target = e
			return true
		}
		x, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = x.Unwrap()
	}
	return false
}

// serviceStopTimeout reads how long the service manager will wait for this service, so a client can
// wait longer than it.
//
// The timeout lives in the service configuration rather than in Tasch's config file, so asking the
// SCM is the only way to know whether a drain will be cut short. Both configurable waits count: the
// preshutdown phase, which the installer sizes from drain_timeout and which runs during machine
// shutdown, and the ordinary stop timeout. Returns 0 when neither can be read.
func serviceStopTimeout(name string) time.Duration {
	scm, err := openSCManager(scmConnectAccess)
	if err != nil {
		return 0
	}
	defer func() { _ = windows.CloseHandle(scm) }()

	s, err := openService(scm, name, serviceQueryStatusAccess|serviceQueryConfigAccess)
	if err != nil {
		return 0
	}
	defer func() { _ = windows.CloseHandle(s) }()

	total := max(serviceDwordConfig(s, serviceInfoTimeout), serviceDwordConfig(s, serviceInfoPreshutdown))
	return time.Duration(total) * time.Millisecond
}

// serviceDwordConfig reads one DWORD field of a service's extended configuration.
func serviceDwordConfig(s windows.Handle, field uint32) uint32 {
	var needed uint32
	// The size probe is expected to fail: it reports how big the buffer has to be, so the error is
	// deliberately ignored and the second call below is the one whose result matters.
	_, _, _ = procQueryServiceConfig2W.Call(uintptr(s), uintptr(field), 0, 0, uintptr(unsafe.Pointer(&needed)))
	if needed < 4 {
		return 0
	}
	buf := make([]byte, needed)
	r, _, _ := procQueryServiceConfig2W.Call(uintptr(s), uintptr(field),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(needed), uintptr(unsafe.Pointer(&needed)))
	if r == 0 {
		return 0
	}
	return binary.LittleEndian.Uint32(buf)
}
