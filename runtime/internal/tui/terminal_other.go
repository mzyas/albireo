//go:build !unix && !windows

package tui

type osTerminalPlatform struct{}

func (osTerminalPlatform) enterRaw(int) {}
func (osTerminalPlatform) exitRaw(int)  {}

func formatTerminalWrite(data string, _ bool) string {
	return data
}

func (t *OSTerminalIO) watchResize(stop chan struct{}) {
	<-stop
}
