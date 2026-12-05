//go:build windows

package tui

import (
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

type osTerminalPlatform struct {
	hasOutMode bool
	origOut    uint32
}

func (p *osTerminalPlatform) enterRaw(stdoutFd int) {
	h := windows.Handle(stdoutFd)
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return
	}
	p.origOut = mode
	p.hasOutMode = true
	next := mode | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	_ = windows.SetConsoleMode(h, next)
}

func (p *osTerminalPlatform) exitRaw(stdoutFd int) {
	if !p.hasOutMode {
		return
	}
	_ = windows.SetConsoleMode(windows.Handle(stdoutFd), p.origOut)
	p.hasOutMode = false
}

func formatTerminalWrite(data string, _ bool) string {
	return data
}

func (t *OSTerminalIO) watchResize(stop chan struct{}) {
	fd := int(t.stdout.Fd())
	lastCols, lastRows, err := term.GetSize(fd)
	if err != nil {
		lastCols, lastRows = 80, 24
	}
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			cols, rows, err := term.GetSize(fd)
			if err != nil || cols <= 0 || rows <= 0 {
				continue
			}
			if cols != lastCols || rows != lastRows {
				lastCols, lastRows = cols, rows
				t.emitResize()
			}
		}
	}
}
