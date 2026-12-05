//go:build !windows && !unix

package tools

import "os/exec"

func newShellCommand(cwd, command string, env []string) *exec.Cmd {
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = cwd
	cmd.Env = env
	return cmd
}

func prepareDirectCommand(_ *exec.Cmd) {}

type managedProc struct {
	cmd *exec.Cmd
}

func startManagedCmd(cmd *exec.Cmd) (*managedProc, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &managedProc{cmd: cmd}, nil
}

func (p *managedProc) KillTree() {
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (p *managedProc) Close() {}
