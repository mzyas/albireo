package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
)

type rpcOutcome struct {
	result json.RawMessage
	err    error
}

type secretBag struct {
	mu     sync.Mutex
	values map[string]struct{}
}

func newSecretBag(initial ...[]string) *secretBag {
	b := &secretBag{values: make(map[string]struct{})}
	for _, list := range initial {
		b.AddAll(list)
	}
	return b
}

func (b *secretBag) Add(val string) {
	if val == "" || b == nil {
		return
	}
	b.mu.Lock()
	b.values[val] = struct{}{}
	b.mu.Unlock()
}

func (b *secretBag) AddAll(vals []string) {
	if b == nil || len(vals) == 0 {
		return
	}
	b.mu.Lock()
	for _, v := range vals {
		if v != "" {
			b.values[v] = struct{}{}
		}
	}
	b.mu.Unlock()
}

func (b *secretBag) Snapshot() []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.values) == 0 {
		return nil
	}
	out := make([]string, 0, len(b.values))
	for v := range b.values {
		out = append(out, v)
	}
	return out
}

func (b *secretBag) Redact(text string) string {
	return core.RedactSecrets(text, b.Snapshot())
}

// StdioMcpTransportOptions configures NewStdioMcpTransport.
type StdioMcpTransportOptions struct {
	ResolvedSecretEnv map[string]string
	KnownSecrets      *secretBag
	MaxMessageBytes   int
}

// StdioMcpTransport communicates with an MCP server over newline-delimited JSON-RPC 2.0 stdio pipes.
type StdioMcpTransport struct {
	cmd            *exec.Cmd
	proc           *managedProc
	stdin          io.WriteCloser
	stdout         io.ReadCloser
	stderr         io.ReadCloser
	knownSecrets   *secretBag
	defaultTimeout time.Duration
	maxMessageSize int

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int64
	closed  bool
	pending map[int64]chan rpcOutcome
	doneCh  chan struct{}

	errTailMu  sync.Mutex
	stderrTail string
}

// NewStdioMcpTransport spawns the configured MCP server subprocess without invoking a shell.
func NewStdioMcpTransport(cfg McpServerConfig, opts StdioMcpTransportOptions) (*StdioMcpTransport, error) {
	defaultTimeout := DefaultMCPTimeout
	if cfg.TimeoutMs > 0 {
		defaultTimeout = time.Duration(cfg.TimeoutMs) * time.Millisecond
	}
	maxMsg := opts.MaxMessageBytes
	if maxMsg <= 0 {
		maxMsg = MaxMCPMessageBytes
	}
	secrets := opts.KnownSecrets
	if secrets == nil {
		secrets = newSecretBag()
	}
	for _, v := range opts.ResolvedSecretEnv {
		secrets.Add(v)
	}

	cmd := exec.Command(cfg.Command, cfg.Args...)
	if cfg.Cwd != "" {
		cmd.Dir = cfg.Cwd
	}
	cmd.Env = mergeProcessEnv(CommandEnv(nil), cfg.Env, opts.ResolvedSecretEnv)
	prepareDirectCommand(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}

	proc, err := startManagedCmd(cmd)
	if err != nil {
		return nil, fmt.Errorf("MCP stdio error: %s", secrets.Redact(err.Error()))
	}

	t := &StdioMcpTransport{
		cmd:            cmd,
		proc:           proc,
		stdin:          stdinPipe,
		stdout:         stdoutPipe,
		stderr:         stderrPipe,
		knownSecrets:   secrets,
		defaultTimeout: defaultTimeout,
		maxMessageSize: maxMsg,
		pending:        make(map[int64]chan rpcOutcome),
		doneCh:         make(chan struct{}),
	}

	go t.runLoops()
	return t, nil
}

func mergeProcessEnv(base []string, overrides ...map[string]string) []string {
	type envItem struct {
		key string
		val string
	}
	normKey := func(k string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(k)
		}
		return k
	}

	index := make(map[string]int, len(base))
	items := make([]envItem, 0, len(base))
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		nk := normKey(k)
		if idx, exists := index[nk]; exists {
			items[idx] = envItem{key: k, val: v}
		} else {
			index[nk] = len(items)
			items = append(items, envItem{key: k, val: v})
		}
	}
	for _, bag := range overrides {
		for k, v := range bag {
			nk := normKey(k)
			if idx, exists := index[nk]; exists {
				items[idx] = envItem{key: k, val: v}
			} else {
				index[nk] = len(items)
				items = append(items, envItem{key: k, val: v})
			}
		}
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.key + "=" + it.val
	}
	return out
}

func (t *StdioMcpTransport) runLoops() {
	defer close(t.doneCh)
	defer t.proc.Close()

	var wg sync.WaitGroup
	wg.Add(2)

	// Drain stderr tail (last 2000 runes).
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := t.stderr.Read(buf)
			if n > 0 {
				t.appendStderr(string(buf[:n]))
			}
			if err != nil {
				return
			}
		}
	}()

	// Drain stdout JSON-RPC lines with immediate bounded-line overflow detection.
	stdoutOverflow := false
	go func() {
		defer wg.Done()
		bufSize := min(t.maxMessageSize+1, 64*1024)
		if bufSize < 256 {
			bufSize = 256
		}
		br := bufio.NewReaderSize(t.stdout, bufSize)
		for {
			lineBytes, overflowed, err := readBoundedStdioLine(br, t.maxMessageSize)
			if overflowed {
				stdoutOverflow = true
				t.rejectAll(fmt.Errorf("MCP stdio output line exceeded %d byte limit.", t.maxMessageSize))
				_ = t.Close()
				return
			}
			if len(lineBytes) > 0 {
				trimmed := strings.TrimSpace(string(lineBytes))
				if trimmed != "" {
					t.handleMessage(trimmed)
				}
			}
			if err != nil {
				return
			}
		}
	}()

	wg.Wait()
	waitErr := t.cmd.Wait()

	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()

	if !closed && !stdoutOverflow {
		t.errTailMu.Lock()
		detail := strings.TrimSpace(t.stderrTail)
		t.errTailMu.Unlock()

		exitCode := "unknown"
		if waitErr == nil {
			exitCode = "0"
		} else if t.cmd.ProcessState != nil && t.cmd.ProcessState.Exited() {
			exitCode = fmt.Sprintf("%d", t.cmd.ProcessState.ExitCode())
		}
		msg := fmt.Sprintf("MCP server exited (%s)", exitCode)
		if detail != "" {
			msg += ": " + detail
		}
		t.rejectAll(errors.New(t.knownSecrets.Redact(msg)))
	}
}

func readBoundedStdioLine(br *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(line)+len(frag) > maxBytes {
			return nil, true, nil
		}
		line = append(line, frag...)
		if err != bufio.ErrBufferFull {
			return line, false, err
		}
	}
}

func (t *StdioMcpTransport) appendStderr(chunk string) {
	t.errTailMu.Lock()
	combined := t.stderrTail + chunk
	runes := []rune(combined)
	if len(runes) > 2000 {
		combined = string(runes[len(runes)-2000:])
	}
	t.stderrTail = combined
	t.errTailMu.Unlock()
}

func (t *StdioMcpTransport) handleMessage(line string) {
	var envelope struct {
		ID     any             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &envelope); err != nil {
		return
	}
	idVal, ok := parseJSONRPCID(envelope.ID)
	if !ok {
		return
	}

	t.mu.Lock()
	ch, exists := t.pending[idVal]
	if exists {
		delete(t.pending, idVal)
	}
	t.mu.Unlock()
	if !exists {
		return
	}

	if envelope.Error != nil {
		msg := envelope.Error.Message
		if msg == "" {
			msg = "MCP JSON-RPC error"
		}
		ch <- rpcOutcome{err: errors.New(t.knownSecrets.Redact(msg))}
		return
	}
	ch <- rpcOutcome{result: envelope.Result}
}

func parseJSONRPCID(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		if float64(int64(x)) == x {
			return int64(x), true
		}
		return 0, false
	case int64:
		return x, true
	case int:
		return int64(x), true
	default:
		return 0, false
	}
}

func (t *StdioMcpTransport) rejectAll(err error) {
	t.mu.Lock()
	pending := t.pending
	t.pending = make(map[int64]chan rpcOutcome)
	t.mu.Unlock()

	for _, ch := range pending {
		select {
		case ch <- rpcOutcome{err: err}:
		default:
		}
	}
}

func (t *StdioMcpTransport) Request(ctx context.Context, method string, params map[string]any, timeoutOverride time.Duration) (json.RawMessage, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, errors.New("MCP request aborted.")
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errors.New("MCP stdio transport is closed.")
	}
	t.nextID++
	id := t.nextID
	ch := make(chan rpcOutcome, 1)
	t.pending[id] = ch
	t.mu.Unlock()

	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		reqObj["params"] = params
	}
	payload, err := json.Marshal(reqObj)
	if err != nil {
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		return nil, err
	}

	t.writeMu.Lock()
	_, werr := t.stdin.Write(append(payload, '\n'))
	t.writeMu.Unlock()
	if werr != nil {
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		return nil, fmt.Errorf("Failed to write to MCP server: %s", werr.Error())
	}

	timeout := t.defaultTimeout
	if timeoutOverride > 0 {
		timeout = timeoutOverride
	}
	var timer *time.Timer
	var timerC <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	select {
	case out := <-ch:
		return out.result, out.err
	case <-timerC:
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		return nil, fmt.Errorf("MCP request %q timed out after %dms.", method, timeout.Milliseconds())
	case <-ctxDone:
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		return nil, errors.New("MCP request aborted.")
	}
}

func (t *StdioMcpTransport) Notify(_ context.Context, method string, params map[string]any) error {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return errors.New("MCP stdio transport is closed.")
	}
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	t.writeMu.Lock()
	_, werr := t.stdin.Write(append(payload, '\n'))
	t.writeMu.Unlock()
	if werr != nil {
		return fmt.Errorf("Failed to send MCP notification: %s", werr.Error())
	}
	return nil
}

func (t *StdioMcpTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		done := t.doneCh
		t.mu.Unlock()
		<-done
		return nil
	}
	t.closed = true
	t.mu.Unlock()

	t.rejectAll(errors.New("MCP stdio transport closed."))
	_ = t.stdin.Close()
	t.proc.KillTree()

	select {
	case <-t.doneCh:
	case <-time.After(killGraceDelay):
		t.proc.Close()
	}
	return nil
}
