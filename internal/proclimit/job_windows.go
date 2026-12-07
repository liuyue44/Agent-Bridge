//go:build windows

package proclimit

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ConfigureCmd hides console windows for background CLI subprocesses on Windows
// (preventing cmd.exe flash windows when running pi.cmd / codex / omp from a GUI host).
func ConfigureCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
}

// Guard binds a single agent session's process tree to a Windows Job Object,
// enforcing a per-session memory ceiling and ensuring clean tree termination.
type Guard struct {
	mu      sync.Mutex
	job     windows.Handle
	limitMB int
	closed  bool
}

type Stats struct {
	MemoryMB     float64 `json:"memoryMb"`
	PeakMemoryMB float64 `json:"peakMemoryMb"`
	LimitMB      int     `json:"limitMb"`
	ActiveProcs  int     `json:"activeProcs"`
}

func NewGuard(limitMB int) (*Guard, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}

	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if limitMB > 0 {
		info.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_JOB_MEMORY
		info.JobMemoryLimit = uintptr(limitMB) << 20
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("configure job object: %w", err)
	}

	return &Guard{job: job, limitMB: limitMB}, nil
}

func (g *Guard) Attach(pid int) error {
	if g == nil || pid <= 0 {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.job == 0 {
		return nil
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(proc)
	return windows.AssignProcessToJobObject(g.job, proc)
}

var (
	modPsapi                   = syscall.NewLazyDLL("psapi.dll")
	procGetProcessMemoryInfo   = modPsapi.NewProc("GetProcessMemoryInfo")
	modKernel32                = syscall.NewLazyDLL("kernel32.dll")
	procQueryJobObject         = modKernel32.NewProc("QueryInformationJobObject")
)

const (
	jobObjectBasicAccountingInfo    = 1
	jobObjectBasicProcessIDList     = 3
	jobObjectExtendedLimitInfoClass = 9
)

type processMemoryCounters struct {
	CB                         uint32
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

type jobProcessIDList struct {
	NumberOfAssignedProcesses uint32
	NumberOfProcessIdsInList  uint32
	ProcessIdList             [256]uintptr
}

func (g *Guard) Stats() Stats {
	if g == nil {
		return Stats{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := Stats{LimitMB: g.limitMB}
	if g.closed || g.job == 0 {
		return st
	}

	var ext windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	var retLen uint32
	r1, _, _ := procQueryJobObject.Call(
		uintptr(g.job),
		uintptr(jobObjectExtendedLimitInfoClass),
		uintptr(unsafe.Pointer(&ext)),
		unsafe.Sizeof(ext),
		uintptr(unsafe.Pointer(&retLen)),
	)
	if r1 != 0 {
		st.PeakMemoryMB = round1(float64(ext.PeakJobMemoryUsed) / (1024 * 1024))
	}

	var pids jobProcessIDList
	r2, _, err2 := procQueryJobObject.Call(
		uintptr(g.job),
		uintptr(jobObjectBasicProcessIDList),
		uintptr(unsafe.Pointer(&pids)),
		unsafe.Sizeof(pids),
		uintptr(unsafe.Pointer(&retLen)),
	)
	if r2 != 0 || err2 == windows.ERROR_MORE_DATA {
		st.ActiveProcs = int(pids.NumberOfAssignedProcesses)
		var totalWS uint64
		count := min(int(pids.NumberOfProcessIdsInList), len(pids.ProcessIdList))
		for i := 0; i < count; i++ {
			totalWS += queryProcessWorkingSet(uint32(pids.ProcessIdList[i]))
		}
		st.MemoryMB = round1(float64(totalWS) / (1024 * 1024))
		if st.MemoryMB > st.PeakMemoryMB {
			st.PeakMemoryMB = st.MemoryMB
		}
	}
	return st
}

func queryProcessWorkingSet(pid uint32) uint64 {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var pmc processMemoryCounters
	pmc.CB = uint32(unsafe.Sizeof(pmc))
	r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.CB))
	if r == 0 {
		return 0
	}
	return uint64(pmc.WorkingSetSize)
}

func (g *Guard) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.job == 0 {
		return nil
	}
	g.closed = true
	_ = windows.TerminateJobObject(g.job, 1)
	err := windows.CloseHandle(g.job)
	g.job = 0
	return err
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}
