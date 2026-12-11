//go:build darwin

package stages

import (
	"syscall"
	"unsafe"
)

// proc_pid_rusage(pid, RUSAGE_INFO_V4, &info) is what `/usr/bin/time -l` and Activity Monitor's "Memory" column read.
// libproc implements it as the proc_info system call, which is called directly here so tfpp keeps building without cgo.
const (
	procInfoCallPidRusage = 9
	rusageInfoV4          = 4

	// indexes of the uint64 fields of struct rusage_info_v4 that follow its 16 byte uuid (bsd/sys/resource.h)
	riLifetimeMaxPhysFootprint = 28
	riInstructions             = 29
	riFields                   = 35
)

type rusageInfo struct {
	_ [16]byte
	f [riFields]uint64
}

// readProcUsage works for any process of the same user, running or a zombie.
func readProcUsage(pid int) (procUsage, bool) {
	var ri rusageInfo
	//nolint:gosec // G103: the kernel fills a struct of ours, which is the only way to pass it one
	_, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, procInfoCallPidRusage, uintptr(pid), rusageInfoV4, 0, uintptr(unsafe.Pointer(&ri)), 0)
	if errno != 0 {
		return procUsage{}, false
	}
	//nolint:gosec // G115: byte and instruction counts of one process are far below the int64 range
	return procUsage{Private: int64(ri.f[riLifetimeMaxPhysFootprint]), Instructions: int64(ri.f[riInstructions])}, true
}
