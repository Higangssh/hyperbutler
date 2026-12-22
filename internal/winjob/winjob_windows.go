//go:build windows

// Package winjob tells how this process depends on the Windows job object it runs in.
//
// Being in a job says little: on Windows 11 a program that Explorer starts is in one, and if it
// breaks away from that, it is still in the job of the whole Windows session. What counts is
// whether the job lets go of its processes.
package winjob

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

const breakaway = windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK | windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK

// CanLeave reports whether a child that this process starts with CREATE_BREAKAWAY_FROM_JOB
// leaves its job. It does if there is none. Of nested jobs, only the innermost is seen: a child
// that leaves that one may stay in an outer one, and Bound tells it so.
func CanLeave() bool {
	in, flags := job()
	return !in || flags&breakaway != 0
}

// Bound reports whether this process is in a job that keeps its processes, or ends them when
// its last handle closes. Its end then depends on the program that made the job.
func Bound() bool {
	in, flags := job()
	return in && bound(flags)
}

func bound(flags uint32) bool {
	return flags&breakaway == 0 || flags&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE != 0
}

// job reports whether this process is in a job, and the limits of the innermost one. Limits
// that cannot be read count as none, so as a job that keeps its processes.
func job() (in bool, flags uint32) {
	var r int32
	if ok, _, _ := procIsProcessInJob.Call(uintptr(windows.CurrentProcess()), 0, uintptr(unsafe.Pointer(&r))); ok == 0 || r == 0 {
		return false, 0
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	// Handle 0: the job of this process.
	if err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return true, 0
	}
	return true, info.BasicLimitInformation.LimitFlags
}
