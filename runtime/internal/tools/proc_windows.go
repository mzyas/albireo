//go:build windows

package tools

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

func newShellCommand(cwd, command string, env []string) *exec.Cmd {
	comspec := os.Getenv("COMSPEC")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	cmd := exec.Command(comspec)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.SysProcAttr = &windows.SysProcAttr{
		HideWindow: true,
		CmdLine:    fmt.Sprintf(`"%s" /d /s /c "%s"`, comspec, command),
	}
	return cmd
}

func prepareDirectCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &windows.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
}

type managedProc struct {
	cmd       *exec.Cmd
	mu        sync.Mutex
	job       windows.Handle
	jobActive bool
	closed    bool
	pid       int
}

func startManagedCmd(cmd *exec.Cmd) (*managedProc, error) {
	job, err := windows.CreateJobObject(nil, nil)
	jobOK := err == nil && job != 0
	if jobOK {
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		_, jerr := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		)
		if jerr != nil {
			_ = windows.CloseHandle(job)
			job = 0
			jobOK = false
		}
	}

	if err := cmd.Start(); err != nil {
		if jobOK {
			_ = windows.CloseHandle(job)
		}
		return nil, err
	}

	mp := &managedProc{
		cmd:       cmd,
		job:       job,
		jobActive: false,
		pid:       cmd.Process.Pid,
	}

	if jobOK && cmd.Process != nil && cmd.Process.Pid > 0 {
		h, oerr := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
		if oerr == nil {
			if aerr := windows.AssignProcessToJobObject(job, h); aerr == nil {
				mp.jobActive = true
			}
			_ = windows.CloseHandle(h)
		}
	}
	return mp, nil
}

func (p *managedProc) KillTree() {
	p.mu.Lock()
	job := p.job
	jobActive := p.jobActive
	closed := p.closed
	pid := p.pid
	p.mu.Unlock()

	if !closed && job != 0 && jobActive {
		_ = windows.TerminateJobObject(job, 1)
	}
	if pid > 0 && (!jobActive || closed || job == 0) {
		tk := exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/t", "/f")
		tk.SysProcAttr = &windows.SysProcAttr{HideWindow: true}
		_ = tk.Run()
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	}
}

func (p *managedProc) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	job := p.job
	p.job = 0
	p.jobActive = false
	p.mu.Unlock()

	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}
