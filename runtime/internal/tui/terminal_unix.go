//go:build unix

package tui

import (
	"os"
	"os/signal"
	"strings"
	"syscall"
)

type osTerminalPlatform struct{}

func (osTerminalPlatform) enterRaw(int) {}
func (osTerminalPlatform) exitRaw(int)  {}

// On Unix raw mode disables OPOST, so bare LF must become CRLF on stdout.
func formatTerminalWrite(data string, raw bool) string {
	if !raw || !strings.ContainsRune(data, '\n') {
		return data
	}
	var b strings.Builder
	b.Grow(len(data) + 16)
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' && (i == 0 || data[i-1] != '\r') {
			b.WriteByte('\r')
		}
		b.WriteByte(data[i])
	}
	return b.String()
}

func (t *OSTerminalIO) watchResize(stop chan struct{}) {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGWINCH)
	defer signal.Stop(ch)
	for {
		select {
		case <-stop:
			return
		case <-ch:
			t.emitResize()
		}
	}
}
