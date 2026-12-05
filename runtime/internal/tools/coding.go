package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

const (
	MaxReadChars           = 200_000
	MaxEditBytes           = 2_000_000
	MaxGrepMatches         = 100
	MaxToolOutputChars     = 30_000
	DefaultCommandTimeout  = 60 * time.Second
	DefaultMaxCommandBytes = 1024 * 1024
	killGraceDelay         = 200 * time.Millisecond
)

var secretEnvNames = map[string]struct{}{
	"ANTHROPIC_API_KEY":    {},
	"ANTHROPIC_AUTH_TOKEN": {},
	"GEMINI_API_KEY":       {},
	"GOOGLE_API_KEY":       {},
	"OPENAI_API_KEY":       {},
	"OPENAI_ADMIN_KEY":     {},
}

// ResolveInside resolves path p relative to cwd and rejects any target escaping cwd.
func ResolveInside(cwd, p string) (string, error) {
	root, err := filepath.Abs(cwd)
	if err != nil {
		return "", err
	}
	var target string
	switch {
	case filepath.IsAbs(p) || hasWinDrivePrefix(p):
		target, err = filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("path escapes the workspace: %s", p)
		}
	case strings.HasPrefix(p, `\`) || strings.HasPrefix(p, `/`):
		// Rooted path without drive on Windows or POSIX root path.
		target, err = filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("path escapes the workspace: %s", p)
		}
	default:
		target = filepath.Clean(filepath.Join(root, p))
	}

	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path escapes the workspace: %s", p)
	}
	return target, nil
}

func hasWinDrivePrefix(p string) bool {
	if len(p) < 2 {
		return false
	}
	c := p[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && p[1] == ':'
}

// CommandEnv returns a clean copy of env (defaulting to os.Environ()) with known LLM credentials removed.
func CommandEnv(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, secret := secretEnvNames[strings.ToUpper(name)]; secret {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func clipToolText(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "\n…[truncated]"
}

func requireToolCwd(boundCwd, ctxCwd string) (string, error) {
	if strings.TrimSpace(boundCwd) != "" {
		return boundCwd, nil
	}
	if strings.TrimSpace(ctxCwd) != "" {
		return ctxCwd, nil
	}
	return "", errors.New("This tool requires a workspace directory (cwd).")
}

// CodingOptions configures CreateCodingTools and CreateCodingPack.
type CodingOptions struct {
	Cwd             string
	CommandTimeout  time.Duration
	MaxCommandBytes int
}

// CreateCodingTools builds the 6 workspace coding tools optionally bound to opts.Cwd.
func CreateCodingTools(opts CodingOptions) []*core.Tool {
	boundCwd := opts.Cwd
	cmdTimeout := opts.CommandTimeout
	if cmdTimeout <= 0 {
		cmdTimeout = DefaultCommandTimeout
	}
	maxCmdBytes := opts.MaxCommandBytes
	if maxCmdBytes <= 0 {
		maxCmdBytes = DefaultMaxCommandBytes
	}

	readFileTool := &core.Tool{
		Name:         "read_file",
		Description:  "Read a UTF-8 text file inside the workspace.",
		Risk:         core.RiskRead,
		Capabilities: []core.ToolCapability{core.CapFSRead},
		Concurrency:  core.ConcurrencyParallel,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Path relative to the workspace root",
				},
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, tctx core.ToolContext) (types.ToolOutput, error) {
			root, err := requireToolCwd(boundCwd, tctx.Cwd)
			if err != nil {
				return types.ToolOutput{}, err
			}
			target, err := ResolveInside(root, core.InputString(input, "path"))
			if err != nil {
				return types.ToolOutput{}, err
			}
			raw, err := os.ReadFile(target)
			if err != nil {
				return types.ToolOutput{}, err
			}
			return types.ToolOutput{Text: clipToolText(string(raw), MaxReadChars)}, nil
		},
	}

	listDirTool := &core.Tool{
		Name:         "list_dir",
		Description:  "List entries of a directory inside the workspace. Directories end with '/'.",
		Risk:         core.RiskRead,
		Capabilities: []core.ToolCapability{core.CapFSRead},
		Concurrency:  core.ConcurrencyParallel,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"default":     ".",
					"description": "Directory relative to the workspace root",
				},
			},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, tctx core.ToolContext) (types.ToolOutput, error) {
			root, err := requireToolCwd(boundCwd, tctx.Cwd)
			if err != nil {
				return types.ToolOutput{}, err
			}
			rel := core.InputString(input, "path")
			if rel == "" {
				rel = "."
			}
			target, err := ResolveInside(root, rel)
			if err != nil {
				return types.ToolOutput{}, err
			}
			entries, err := os.ReadDir(target)
			if err != nil {
				return types.ToolOutput{}, err
			}
			if len(entries) == 0 {
				return types.ToolOutput{Text: "(empty)"}, nil
			}
			lines := make([]string, len(entries))
			for i, e := range entries {
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				lines[i] = name
			}
			return types.ToolOutput{Text: strings.Join(lines, "\n")}, nil
		},
	}

	grepTool := &core.Tool{
		Name:        "grep",
		Description: "Search file contents in the workspace with a regular expression (RE2 linear-time syntax, matched against one line at a time). Returns one `path:line: text` line per match, with paths you can pass to read_file. Skips .git and node_modules, binary files, files over 1 MB, and symbolic links.",
		Risk:        core.RiskRead,
		Capabilities: []core.ToolCapability{
			core.CapFSRead,
		},
		Concurrency: core.ConcurrencyParallel,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Regular expression, e.g. `function\\s+\\w+`",
				},
				"path": map[string]any{
					"type":        "string",
					"default":     ".",
					"description": "File or directory to search, relative to the workspace root",
				},
				"include": map[string]any{
					"type":        "string",
					"description": "Glob over paths below `path`, e.g. `*.ts` (any depth) or `src/**/*.tsx`; supports * ** ? {a,b}",
				},
				"ignore_case": map[string]any{
					"type":    "boolean",
					"default": false,
				},
			},
			"required":             []string{"pattern"},
			"additionalProperties": false,
		},
		Run: func(ctx context.Context, input map[string]any, tctx core.ToolContext) (types.ToolOutput, error) {
			root, err := requireToolCwd(boundCwd, tctx.Cwd)
			if err != nil {
				return types.ToolOutput{}, err
			}
			rel := core.InputString(input, "path")
			if rel == "" {
				rel = "."
			}
			target, err := ResolveInside(root, rel)
			if err != nil {
				return types.ToolOutput{}, err
			}
			res, err := RunSearch(ctx, SearchOptions{
				Target:     target,
				Root:       root,
				Pattern:    core.InputString(input, "pattern"),
				IgnoreCase: core.InputBool(input, "ignore_case", false),
				Include:    core.InputString(input, "include"),
				MaxMatches: MaxGrepMatches,
			})
			if err != nil {
				return types.ToolOutput{}, err
			}
			return types.ToolOutput{Text: FormatSearchResult(res, MaxGrepMatches)}, nil
		},
	}

	writeFileTool := &core.Tool{
		Name:         "write_file",
		Description:  "Create or overwrite a UTF-8 text file inside the workspace.",
		Risk:         core.RiskWrite,
		Capabilities: []core.ToolCapability{core.CapFSWrite},
		Concurrency:  core.ConcurrencySequential,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Path relative to the workspace root",
				},
				"contents": map[string]any{
					"type": "string",
				},
			},
			"required":             []string{"path", "contents"},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, tctx core.ToolContext) (types.ToolOutput, error) {
			root, err := requireToolCwd(boundCwd, tctx.Cwd)
			if err != nil {
				return types.ToolOutput{}, err
			}
			rel := core.InputString(input, "path")
			contents := core.InputString(input, "contents")
			target, err := ResolveInside(root, rel)
			if err != nil {
				return types.ToolOutput{}, err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return types.ToolOutput{}, err
			}
			if err := os.WriteFile(target, []byte(contents), 0o644); err != nil {
				return types.ToolOutput{}, err
			}
			return types.ToolOutput{Text: fmt.Sprintf("wrote %d chars to %s", len([]rune(contents)), rel)}, nil
		},
	}

	editFileTool := &core.Tool{
		Name:         "edit_file",
		Description:  "Edit an existing UTF-8 text file in the workspace by replacing an exact string. old_string must match the file exactly (whitespace and indentation included) and be unique: include enough surrounding lines to make it so, or set replace_all to change every occurrence. Prefer this over write_file for changes to existing files, and read the file first.",
		Risk:         core.RiskWrite,
		Capabilities: []core.ToolCapability{core.CapFSWrite},
		Concurrency:  core.ConcurrencySequential,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Path relative to the workspace root",
				},
				"old_string": map[string]any{
					"type":        "string",
					"description": "The exact text to replace",
				},
				"new_string": map[string]any{
					"type":        "string",
					"description": "The replacement text; may be empty to delete",
				},
				"replace_all": map[string]any{
					"type":        "boolean",
					"default":     false,
					"description": "Replace every occurrence instead of requiring a unique match",
				},
			},
			"required":             []string{"path", "old_string", "new_string"},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, tctx core.ToolContext) (types.ToolOutput, error) {
			root, err := requireToolCwd(boundCwd, tctx.Cwd)
			if err != nil {
				return types.ToolOutput{}, err
			}
			rel := core.InputString(input, "path")
			target, err := ResolveInside(root, rel)
			if err != nil {
				return types.ToolOutput{}, err
			}
			buf, err := os.ReadFile(target)
			if err != nil {
				return types.ToolOutput{}, err
			}
			if len(buf) > MaxEditBytes {
				return types.ToolOutput{}, fmt.Errorf("%s is too large to edit (limit %d bytes).", rel, MaxEditBytes)
			}
			if bytes.IndexByte(buf, 0) >= 0 || !utf8.Valid(buf) {
				return types.ToolOutput{}, fmt.Errorf("%s is not a UTF-8 text file, so it cannot be edited safely.", rel)
			}
			edit, err := ApplyEdit(
				string(buf),
				core.InputString(input, "old_string"),
				core.InputString(input, "new_string"),
				core.InputBool(input, "replace_all", false),
			)
			if err != nil {
				return types.ToolOutput{}, err
			}
			if err := os.WriteFile(target, []byte(edit.Text), 0o644); err != nil {
				return types.ToolOutput{}, err
			}
			if edit.Count == 1 {
				return types.ToolOutput{Text: fmt.Sprintf("Edited %s: replaced 1 occurrence at line %d.", rel, edit.Line)}, nil
			}
			return types.ToolOutput{Text: fmt.Sprintf("Edited %s: replaced %d occurrences (the first at line %d).", rel, edit.Count, edit.Line)}, nil
		},
	}

	runCommandTool := &core.Tool{
		Name:         "run_command",
		Description:  "Run a shell command in the workspace root (60s timeout). Returns stdout, stderr and the exit code.",
		Risk:         core.RiskExec,
		Capabilities: []core.ToolCapability{core.CapExec},
		Concurrency:  core.ConcurrencySequential,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string"},
			},
			"required":             []string{"command"},
			"additionalProperties": false,
		},
		Run: func(ctx context.Context, input map[string]any, tctx core.ToolContext) (types.ToolOutput, error) {
			root, err := requireToolCwd(boundCwd, tctx.Cwd)
			if err != nil {
				return types.ToolOutput{}, err
			}
			return executeShellCommand(ctx, root, core.InputString(input, "command"), cmdTimeout, maxCmdBytes, tctx.OnUpdate)
		},
	}

	return []*core.Tool{readFileTool, listDirTool, grepTool, writeFileTool, editFileTool, runCommandTool}
}

func executeShellCommand(
	ctx context.Context,
	root, command string,
	timeout time.Duration,
	maxBytes int,
	onUpdate func(types.ToolUpdate),
) (types.ToolOutput, error) {
	if ctx != nil && ctx.Err() != nil {
		return types.ToolOutput{}, ctx.Err()
	}

	cmd := newShellCommand(root, command, CommandEnv(nil))
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return types.ToolOutput{}, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return types.ToolOutput{}, err
	}

	proc, err := startManagedCmd(cmd)
	if err != nil {
		fallback := "exit ?\n\n[stderr]\n" + err.Error()
		return types.ToolOutput{Text: clipToolText(fallback, MaxToolOutputChars)}, nil
	}
	defer proc.Close()

	var (
		mu           sync.Mutex
		stdoutBuf    strings.Builder
		stderrBuf    strings.Builder
		outDec       utf8StreamDecoder
		errDec       utf8StreamDecoder
		totalBytes   int
		overflow     bool
		overflowOnce sync.Once
		overflowCh   = make(chan struct{})
		timedOut     bool
		aborted      bool
	)

	emitText := func(text string) {
		if text != "" && onUpdate != nil {
			t := text
			onUpdate(types.ToolUpdate{Text: &t})
		}
	}

	readPipe := func(r io.Reader, isErr bool, wg *sync.WaitGroup) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				mu.Lock()
				alreadyStopped := overflow || aborted || timedOut
				if !alreadyStopped {
					totalBytes += n
					if totalBytes > maxBytes {
						overflow = true
						mu.Unlock()
						proc.KillTree()
						overflowOnce.Do(func() { close(overflowCh) })
						// Drain any remaining pipe reads after kill
						continue
					}
					var text string
					if isErr {
						text = errDec.Write(chunk)
						stderrBuf.WriteString(text)
					} else {
						text = outDec.Write(chunk)
						stdoutBuf.WriteString(text)
					}
					mu.Unlock()
					emitText(text)
				} else {
					mu.Unlock()
				}
			}
			if rerr != nil {
				return
			}
		}
	}

	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	go readPipe(stdoutPipe, false, &pipeWG)
	go readPipe(stderrPipe, true, &pipeWG)

	waitDone := make(chan error, 1)
	go func() {
		pipeWG.Wait()
		waitDone <- cmd.Wait()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var waitErr error
	var baseDone <-chan struct{}
	if ctx != nil {
		baseDone = ctx.Done()
	}

	select {
	case waitErr = <-waitDone:
	case <-overflowCh:
		select {
		case waitErr = <-waitDone:
		case <-time.After(killGraceDelay):
			proc.Close()
		}
	case <-timer.C:
		mu.Lock()
		timedOut = true
		mu.Unlock()
		proc.KillTree()
		select {
		case waitErr = <-waitDone:
		case <-time.After(killGraceDelay):
			proc.Close()
		}
	case <-baseDone:
		mu.Lock()
		aborted = true
		mu.Unlock()
		proc.KillTree()
		select {
		case <-waitDone:
		case <-time.After(killGraceDelay):
			proc.Close()
		}
		return types.ToolOutput{}, ctx.Err()
	}

	mu.Lock()
	outTail := outDec.Flush()
	if outTail != "" {
		stdoutBuf.WriteString(outTail)
	}
	errTail := errDec.Flush()
	if errTail != "" {
		stderrBuf.WriteString(errTail)
	}
	isOverflow := overflow
	isTimedOut := timedOut
	stdoutText := stdoutBuf.String()
	stderrText := stderrBuf.String()
	mu.Unlock()

	emitText(outTail)
	emitText(errTail)

	if isOverflow {
		msg := fmt.Sprintf("[output exceeded %d byte limit]", maxBytes)
		if maxBytes == DefaultMaxCommandBytes {
			msg = "[output exceeded 1 MiB limit]"
		}
		if stderrText != "" {
			stderrText += "\n" + msg
		} else {
			stderrText = msg
		}
	}
	if isTimedOut {
		msg := fmt.Sprintf("[timed out after %.0fs]", timeout.Seconds())
		if timeout == DefaultCommandTimeout {
			msg = "[timed out after 60s]"
		}
		if stderrText != "" {
			stderrText += "\n" + msg
		} else {
			stderrText = msg
		}
	}

	exitCodeStr := "?"
	exitCodeOK := false
	if waitErr == nil {
		exitCodeStr = "0"
		exitCodeOK = true
	} else if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
		code := cmd.ProcessState.ExitCode()
		exitCodeStr = fmt.Sprintf("%d", code)
		exitCodeOK = code == 0
	}

	if exitCodeOK && !isOverflow && !isTimedOut {
		extra := ""
		if stderrText != "" {
			extra = "\n[stderr]\n" + stderrText
		}
		return types.ToolOutput{Text: clipToolText("exit 0\n"+stdoutText+extra, MaxToolOutputChars)}, nil
	}

	errDetail := stderrText
	if errDetail == "" {
		if waitErr != nil {
			errDetail = waitErr.Error()
		} else {
			errDetail = "command failed"
		}
	}
	return types.ToolOutput{Text: clipToolText(fmt.Sprintf("exit %s\n%s\n[stderr]\n%s", exitCodeStr, stdoutText, errDetail), MaxToolOutputChars)}, nil
}

// CreateCodingPack packages CreateCodingTools as a mountable CapabilityPack bound to opts.Cwd.
func CreateCodingPack(opts CodingOptions) *core.CapabilityPack {
	return &core.CapabilityPack{
		ID:          "coding",
		Description: "Inspect, search, edit files and run commands inside a workspace directory.",
		Tools:       CreateCodingTools(opts),
		Prompt:      fmt.Sprintf("Coding workspace: %s (platform: %s). Use the workspace tools to inspect and change files inside this directory.", opts.Cwd, runtime.GOOS),
		Resources:   map[string]any{"cwd": opts.Cwd},
	}
}

// BuiltinTools returns default unbound coding tools resolving relative to each call's ToolContext.Cwd.
func BuiltinTools() []*core.Tool {
	return CreateCodingTools(CodingOptions{})
}
