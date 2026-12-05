// Package tui implements Albiagent's lightweight primary-screen streaming TUI
// with line-level differential rendering, ANSI sanitization, Unicode grapheme
// editing, and local slash command dispatch.
package tui

import (
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/term"
)

// Control sequence constants shared across terminal IO, renderer, and text utilities.
const (
	BSU         = "\x1b[?2026h"
	ESU         = "\x1b[?2026l"
	HIDE_CURSOR = "\x1b[?25l"
	SHOW_CURSOR = "\x1b[?25h"
	PASTE_ON    = "\x1b[?2004h"
	PASTE_OFF   = "\x1b[?2004l"
	RESET       = "\x1b[0m"
)

// TerminalIO abstracts raw-mode terminal capabilities so TUI logic runs headlessly in tests.
type TerminalIO interface {
	IsTTY() bool
	Columns() int
	Rows() int
	ColorEnabled() bool
	Write(data string)
	SetRawMode(raw bool)
	OnData(listener func(chunk string)) func()
	OnResize(listener func()) func()
	Pause()
	Resume()
}

// DetectColorEnabled mirrors NO_COLOR / FORCE_COLOR / TTY / TERM conventions.
func DetectColorEnabled() bool {
	if v, ok := os.LookupEnv("NO_COLOR"); ok && v != "" {
		return false
	}
	if v, ok := os.LookupEnv("FORCE_COLOR"); ok && v != "0" {
		return true
	}
	return term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("TERM") != "dumb"
}

// OSTerminalIO backs TerminalIO with os.Stdin and os.Stdout.
type OSTerminalIO struct {
	mu            sync.Mutex
	stdin         *os.File
	stdout        *os.File
	rawMode       bool
	rawState      *term.State
	platform      osTerminalPlatform
	paused        bool
	readerStarted bool

	dataMu        sync.Mutex
	dataListeners map[int]func(string)
	nextDataID    int

	resizeMu        sync.Mutex
	resizeListeners map[int]func()
	nextResizeID    int
	resizeStop      chan struct{}
}

// NewOSTerminalIO returns a TerminalIO attached to standard input and output.
func NewOSTerminalIO() *OSTerminalIO {
	return &OSTerminalIO{
		stdin:           os.Stdin,
		stdout:          os.Stdout,
		paused:          true,
		dataListeners:   make(map[int]func(string)),
		resizeListeners: make(map[int]func()),
	}
}

func (t *OSTerminalIO) IsTTY() bool {
	return term.IsTerminal(int(t.stdin.Fd())) && term.IsTerminal(int(t.stdout.Fd()))
}

func (t *OSTerminalIO) Columns() int {
	cols, _, err := term.GetSize(int(t.stdout.Fd()))
	if err != nil || cols <= 0 {
		return 80
	}
	return cols
}

func (t *OSTerminalIO) Rows() int {
	_, rows, err := term.GetSize(int(t.stdout.Fd()))
	if err != nil || rows <= 0 {
		return 24
	}
	return rows
}

func (t *OSTerminalIO) ColorEnabled() bool {
	return DetectColorEnabled()
}

func (t *OSTerminalIO) Write(data string) {
	if data == "" {
		return
	}
	t.mu.Lock()
	raw := t.rawMode
	out := t.stdout
	t.mu.Unlock()
	payload := formatTerminalWrite(data, raw)
	_, _ = io.WriteString(out, payload)
}

func (t *OSTerminalIO) SetRawMode(raw bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	stdinFd := int(t.stdin.Fd())
	stdoutFd := int(t.stdout.Fd())
	if raw {
		if t.rawMode {
			return
		}
		if term.IsTerminal(stdinFd) {
			if st, err := term.MakeRaw(stdinFd); err == nil {
				t.rawState = st
			}
		}
		t.platform.enterRaw(stdoutFd)
		t.rawMode = true
		return
	}

	if !t.rawMode {
		return
	}
	if t.rawState != nil {
		_ = term.Restore(stdinFd, t.rawState)
		t.rawState = nil
	}
	t.platform.exitRaw(stdoutFd)
	t.rawMode = false
}

func (t *OSTerminalIO) OnData(listener func(chunk string)) func() {
	if listener == nil {
		return func() {}
	}
	t.dataMu.Lock()
	id := t.nextDataID
	t.nextDataID++
	t.dataListeners[id] = listener
	needStart := !t.readerStarted
	if needStart {
		t.readerStarted = true
	}
	t.dataMu.Unlock()

	if needStart {
		go t.readLoop()
	}

	return func() {
		t.dataMu.Lock()
		delete(t.dataListeners, id)
		t.dataMu.Unlock()
	}
}

func (t *OSTerminalIO) OnResize(listener func()) func() {
	if listener == nil {
		return func() {}
	}
	t.resizeMu.Lock()
	id := t.nextResizeID
	t.nextResizeID++
	wasEmpty := len(t.resizeListeners) == 0
	t.resizeListeners[id] = listener
	var stopCh chan struct{}
	if wasEmpty {
		stopCh = make(chan struct{})
		t.resizeStop = stopCh
	}
	t.resizeMu.Unlock()

	if wasEmpty {
		go t.watchResize(stopCh)
	}

	return func() {
		t.resizeMu.Lock()
		delete(t.resizeListeners, id)
		var toClose chan struct{}
		if len(t.resizeListeners) == 0 && t.resizeStop != nil {
			toClose = t.resizeStop
			t.resizeStop = nil
		}
		t.resizeMu.Unlock()
		if toClose != nil {
			close(toClose)
		}
	}
}

func (t *OSTerminalIO) Pause() {
	t.mu.Lock()
	t.paused = true
	t.mu.Unlock()
}

func (t *OSTerminalIO) Resume() {
	t.mu.Lock()
	t.paused = false
	t.mu.Unlock()
}

func (t *OSTerminalIO) emitResize() {
	t.resizeMu.Lock()
	listeners := make([]func(), 0, len(t.resizeListeners))
	for _, fn := range t.resizeListeners {
		listeners = append(listeners, fn)
	}
	t.resizeMu.Unlock()
	for _, fn := range listeners {
		fn()
	}
}

func (t *OSTerminalIO) readLoop() {
	buf := make([]byte, 4096)
	var pending []byte
	for {
		n, err := t.stdin.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			valid, rem := splitValidUTF8Prefix(pending, err != nil)
			pending = rem
			if len(valid) > 0 {
				t.mu.Lock()
				paused := t.paused
				t.mu.Unlock()
				if !paused {
					t.dataMu.Lock()
					listeners := make([]func(string), 0, len(t.dataListeners))
					for _, fn := range t.dataListeners {
						listeners = append(listeners, fn)
					}
					t.dataMu.Unlock()
					chunk := string(valid)
					for _, fn := range listeners {
						fn(chunk)
					}
				}
			}
		}
		if err != nil {
			if len(pending) > 0 {
				t.mu.Lock()
				paused := t.paused
				t.mu.Unlock()
				if !paused {
					t.dataMu.Lock()
					listeners := make([]func(string), 0, len(t.dataListeners))
					for _, fn := range t.dataListeners {
						listeners = append(listeners, fn)
					}
					t.dataMu.Unlock()
					chunk := string(pending)
					for _, fn := range listeners {
						fn(chunk)
					}
				}
			}
			return
		}
	}
}

// splitValidUTF8Prefix retains a trailing partial multi-byte UTF-8 sequence unless at EOF.
func splitValidUTF8Prefix(b []byte, atEOF bool) (valid, rem []byte) {
	if atEOF || len(b) == 0 {
		return b, nil
	}
	// Check up to the last 3 bytes for an incomplete rune prefix.
	start := max(0, len(b)-3)
	for i := len(b) - 1; i >= start; i-- {
		if utf8.RuneStart(b[i]) {
			if utf8.FullRune(b[i:]) {
				return b, nil
			}
			out := make([]byte, len(b[:i]))
			copy(out, b[:i])
			rest := make([]byte, len(b[i:]))
			copy(rest, b[i:])
			return out, rest
		}
	}
	return b, nil
}

// MemoryTerminalOptions configures MemoryTerminalIO for automated tests.
type MemoryTerminalOptions struct {
	Columns      int
	Rows         int
	IsTTY        *bool
	ColorEnabled bool
}

// MemoryTerminalIO is a deterministic thread-safe in-memory TerminalIO for tests.
type MemoryTerminalIO struct {
	mu              sync.Mutex
	isTTY           bool
	colorEnabled    bool
	columns         int
	rows            int
	rawMode         bool
	paused          bool
	writes          []string
	dataListeners   map[int]func(string)
	nextDataID      int
	resizeListeners map[int]func()
	nextResizeID    int
}

// NewMemoryTerminalIO creates an in-memory TerminalIO defaulting to 80x24 TTY without colors.
func NewMemoryTerminalIO(opts MemoryTerminalOptions) *MemoryTerminalIO {
	cols := opts.Columns
	if cols <= 0 {
		cols = 80
	}
	rows := opts.Rows
	if rows <= 0 {
		rows = 24
	}
	isTTY := true
	if opts.IsTTY != nil {
		isTTY = *opts.IsTTY
	}
	return &MemoryTerminalIO{
		isTTY:           isTTY,
		colorEnabled:    opts.ColorEnabled,
		columns:         cols,
		rows:            rows,
		paused:          true,
		dataListeners:   make(map[int]func(string)),
		resizeListeners: make(map[int]func()),
	}
}

func (m *MemoryTerminalIO) IsTTY() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.isTTY
}

func (m *MemoryTerminalIO) Columns() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.columns
}

func (m *MemoryTerminalIO) Rows() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rows
}

func (m *MemoryTerminalIO) ColorEnabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.colorEnabled
}

func (m *MemoryTerminalIO) Write(data string) {
	m.mu.Lock()
	m.writes = append(m.writes, data)
	m.mu.Unlock()
}

func (m *MemoryTerminalIO) SetRawMode(raw bool) {
	m.mu.Lock()
	m.rawMode = raw
	m.mu.Unlock()
}

func (m *MemoryTerminalIO) OnData(listener func(chunk string)) func() {
	if listener == nil {
		return func() {}
	}
	m.mu.Lock()
	id := m.nextDataID
	m.nextDataID++
	m.dataListeners[id] = listener
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.dataListeners, id)
		m.mu.Unlock()
	}
}

func (m *MemoryTerminalIO) OnResize(listener func()) func() {
	if listener == nil {
		return func() {}
	}
	m.mu.Lock()
	id := m.nextResizeID
	m.nextResizeID++
	m.resizeListeners[id] = listener
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.resizeListeners, id)
		m.mu.Unlock()
	}
}

func (m *MemoryTerminalIO) Pause() {
	m.mu.Lock()
	m.paused = true
	m.mu.Unlock()
}

func (m *MemoryTerminalIO) Resume() {
	m.mu.Lock()
	m.paused = false
	m.mu.Unlock()
}

// EmitData injects simulated keyboard/paste chunks into registered data listeners.
func (m *MemoryTerminalIO) EmitData(chunk string) {
	m.mu.Lock()
	listeners := make([]func(string), 0, len(m.dataListeners))
	for _, fn := range m.dataListeners {
		listeners = append(listeners, fn)
	}
	m.mu.Unlock()
	for _, fn := range listeners {
		fn(chunk)
	}
}

// Resize updates terminal dimensions and notifies registered resize listeners.
func (m *MemoryTerminalIO) Resize(columns, rows int) {
	m.mu.Lock()
	m.columns = columns
	m.rows = rows
	listeners := make([]func(), 0, len(m.resizeListeners))
	for _, fn := range m.resizeListeners {
		listeners = append(listeners, fn)
	}
	m.mu.Unlock()
	for _, fn := range listeners {
		fn()
	}
}

func (m *MemoryTerminalIO) Output() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.writes, "")
}

func (m *MemoryTerminalIO) Writes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.writes))
	copy(out, m.writes)
	return out
}

func (m *MemoryTerminalIO) LastWrite() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.writes) == 0 {
		return ""
	}
	return m.writes[len(m.writes)-1]
}

func (m *MemoryTerminalIO) ClearWrites() {
	m.mu.Lock()
	m.writes = nil
	m.mu.Unlock()
}

func (m *MemoryTerminalIO) RawMode() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rawMode
}

func (m *MemoryTerminalIO) Paused() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused
}

// Style wraps strings with SGR ANSI escapes when color output is enabled.
type Style struct {
	enabled bool
}

// CreateStyle builds a Style instance.
func CreateStyle(enabled bool) Style {
	return Style{enabled: enabled}
}

func (s Style) Enabled() bool { return s.enabled }

func (s Style) wrap(open, closeCode, text string) string {
	if !s.enabled || text == "" {
		return text
	}
	return "\x1b[" + open + "m" + text + "\x1b[" + closeCode + "m"
}

func (s Style) Bold(text string) string     { return s.wrap("1", "22", text) }
func (s Style) Dim(text string) string      { return s.wrap("2", "22", text) }
func (s Style) Italic(text string) string   { return s.wrap("3", "23", text) }
func (s Style) Blue(text string) string     { return s.wrap("34", "39", text) }
func (s Style) Gold(text string) string     { return s.wrap("33", "39", text) }
func (s Style) Green(text string) string    { return s.wrap("32", "39", text) }
func (s Style) Red(text string) string      { return s.wrap("31", "39", text) }
func (s Style) Cyan(text string) string     { return s.wrap("36", "39", text) }
func (s Style) Gray(text string) string     { return s.wrap("90", "39", text) }
func (s Style) Inverse(text string) string  { return s.wrap("7", "27", text) }
func (s Style) BgSubtle(text string) string { return s.wrap("48;5;236", "49", text) }

// TerminalSession manages idempotent entry and restoration of raw mode and bracketed paste.
type TerminalSession struct {
	mu       sync.Mutex
	terminal TerminalIO
	active   bool
}

// NewTerminalSession returns a guard managing raw mode and paste mode on terminal.
func NewTerminalSession(terminal TerminalIO) *TerminalSession {
	return &TerminalSession{terminal: terminal}
}

func (ts *TerminalSession) Enter() {
	ts.mu.Lock()
	if ts.active {
		ts.mu.Unlock()
		return
	}
	ts.active = true
	termIO := ts.terminal
	ts.mu.Unlock()

	termIO.SetRawMode(true)
	termIO.Resume()
	termIO.Write(PASTE_ON)
}

func (ts *TerminalSession) Exit() {
	ts.mu.Lock()
	if !ts.active {
		ts.mu.Unlock()
		return
	}
	ts.active = false
	termIO := ts.terminal
	ts.mu.Unlock()

	termIO.Write(ESU + PASTE_OFF + SHOW_CURSOR + RESET)
	func() {
		defer func() { termIO.Pause() }()
		termIO.SetRawMode(false)
	}()
}
