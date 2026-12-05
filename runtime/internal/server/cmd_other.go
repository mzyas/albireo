//go:build !windows

package server

import "os/exec"

func hideCmdWindow(_ *exec.Cmd) {}
