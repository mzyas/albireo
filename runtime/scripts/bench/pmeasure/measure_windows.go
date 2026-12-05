package main

import (
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32                      = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW          = kernel32.NewProc("CreateJobObjectW")
	procAssignProcessToJobObject  = kernel32.NewProc("AssignProcessToJobObject")
	procQueryInformationJobObject = kernel32.NewProc("QueryInformationJobObject")
	procResumeThread              = kernel32.NewProc("ResumeThread")
	procK32GetProcessMemoryInfo   = kernel32.NewProc("K32GetProcessMemoryInfo")
)

const (
	createSuspended                     = 0x00000004
	jobObjectBasicAccountingInformation = 1
	jobObjectExtendedLimitInformation   = 9
)

// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION
type jobAccounting struct {
	TotalUserTime             int64 // 100 ns units
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// JOBOBJECT_EXTENDED_LIMIT_INFORMATION (Go's field alignment matches the C layout on 64-bit).
type jobExtendedLimit struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
	IoCounters              [6]uint64
	ProcessMemoryLimit      uintptr
	JobMemoryLimit          uintptr
	PeakProcessMemoryUsed   uintptr
	PeakJobMemoryUsed       uintptr
}

// PROCESS_MEMORY_COUNTERS
type processMemoryCounters struct {
	Cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

func openInheritable(path string, write bool) (syscall.Handle, error) {
	sa := &syscall.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	access, disposition := uint32(syscall.GENERIC_READ), uint32(syscall.OPEN_EXISTING)
	if write {
		access = syscall.GENERIC_WRITE
		if path != "NUL" {
			disposition = syscall.CREATE_ALWAYS
		}
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return syscall.CreateFile(p, access, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, sa, disposition,
		syscall.FILE_ATTRIBUTE_NORMAL, 0)
}

func measure(args []string, stdoutPath string) (result, error) {
	if stdoutPath == "" {
		stdoutPath = "NUL"
	}
	job, _, err := procCreateJobObjectW.Call(0, 0)
	if job == 0 {
		return result{}, err
	}
	defer syscall.CloseHandle(syscall.Handle(job))

	stdin, err := openInheritable("NUL", false)
	if err != nil {
		return result{}, err
	}
	defer syscall.CloseHandle(stdin)
	stdout, err := openInheritable(stdoutPath, true)
	if err != nil {
		return result{}, err
	}
	defer syscall.CloseHandle(stdout)
	stderr, err := openInheritable("NUL", true)
	if err != nil {
		return result{}, err
	}
	defer syscall.CloseHandle(stderr)

	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = syscall.EscapeArg(a)
	}
	cmdline, err := syscall.UTF16PtrFromString(strings.Join(quoted, " "))
	if err != nil {
		return result{}, err
	}
	si := &syscall.StartupInfo{Flags: syscall.STARTF_USESTDHANDLES, StdInput: stdin, StdOutput: stdout, StdErr: stderr}
	si.Cb = uint32(unsafe.Sizeof(*si))
	pi := &syscall.ProcessInformation{}

	// Start suspended so the child is in the job before it can spawn anything.
	start := time.Now()
	if err := syscall.CreateProcess(nil, cmdline, nil, nil, true, createSuspended|syscall.CREATE_UNICODE_ENVIRONMENT,
		nil, nil, si, pi); err != nil {
		return result{}, err
	}
	defer syscall.CloseHandle(pi.Process)
	defer syscall.CloseHandle(pi.Thread)
	if ok, _, err := procAssignProcessToJobObject.Call(job, uintptr(pi.Process)); ok == 0 {
		_ = syscall.TerminateProcess(pi.Process, 1)
		return result{}, err
	}
	procResumeThread.Call(uintptr(pi.Thread))
	if _, err := syscall.WaitForSingleObject(pi.Process, syscall.INFINITE); err != nil {
		return result{}, err
	}
	wall := time.Since(start)

	var code uint32
	if err := syscall.GetExitCodeProcess(pi.Process, &code); err != nil {
		return result{}, err
	}
	var acct jobAccounting
	procQueryInformationJobObject.Call(job, jobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&acct)), unsafe.Sizeof(acct), 0)
	var ext jobExtendedLimit
	procQueryInformationJobObject.Call(job, jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&ext)), unsafe.Sizeof(ext), 0)
	var mem processMemoryCounters
	mem.Cb = uint32(unsafe.Sizeof(mem))
	procK32GetProcessMemoryInfo.Call(uintptr(pi.Process), uintptr(unsafe.Pointer(&mem)), uintptr(mem.Cb))

	return result{
		Exit:         int(code),
		WallMs:       float64(wall.Microseconds()) / 1000,
		UserMs:       float64(acct.TotalUserTime) / 1e4,
		KernelMs:     float64(acct.TotalKernelTime) / 1e4,
		Processes:    int(acct.TotalProcesses),
		PeakRSSMB:    mb(uint64(mem.PeakWorkingSetSize)),
		PeakCommitMB: mb(uint64(ext.PeakJobMemoryUsed)),
	}, nil
}
