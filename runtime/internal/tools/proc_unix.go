//go:build unix

package tools

import (
	"os/exec"
	"sync"
	"syscall"
)

func newShellCommand(cwd, command string, env []string) *exec.Cmd {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func prepareDirectCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

type managedProc struct {
	cmd *exec.Cmd
	mu  sync.Mutex
	pid int
}

func startManagedCmd(cmd *exec.Cmd) (*managedProc, error) {
	prepareDirectCommand(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	return &managedProc{cmd: cmd, pid: pid}, nil
}

func (p *managedProc) KillTree() {
	p.mu.Lock()
	pid := p.pid
	p.mu.Unlock()

	if pid > 0 {
		if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (p *managedProc) Close() {}
