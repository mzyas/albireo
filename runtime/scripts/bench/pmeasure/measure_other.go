//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

func measure(args []string, stdoutPath string) (result, error) {
	cmd := exec.Command(args[0], args[1:]...)
	if stdoutPath != "" {
		f, err := os.Create(stdoutPath)
		if err != nil {
			return result{}, err
		}
		defer f.Close()
		cmd.Stdout = f
	}
	start := time.Now()
	err := cmd.Run()
	wall := time.Since(start)
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return result{}, err
	}

	r := result{Exit: cmd.ProcessState.ExitCode(), WallMs: ms(wall)}
	if ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
		r.UserMs = ms(time.Duration(ru.Utime.Nano()))
		r.KernelMs = ms(time.Duration(ru.Stime.Nano()))
		rss := uint64(ru.Maxrss)
		if runtime.GOOS != "darwin" {
			rss *= 1024 // kilobytes everywhere but macOS
		}
		r.PeakRSSMB = mb(rss)
	}
	return r, nil
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
