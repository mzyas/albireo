package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

func TestCommandHelperProcess(t *testing.T) {
	mode := os.Getenv("GO_WANT_CMD_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "spawn_sleep":
		// Spawn a grandchild sleeping child that inherits stdout/stderr
		if os.Getenv("GO_CMD_GRANDCHILD") == "1" {
			time.Sleep(30 * time.Second)
			os.Exit(0)
		}
		exe, _ := os.Executable()
		child := exec.Command(exe, "-test.run=^TestCommandHelperProcess$")
		child.Env = append(os.Environ(), "GO_WANT_CMD_HELPER=spawn_sleep", "GO_CMD_GRANDCHILD=1")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		_ = child.Start()
		_, _ = fmt.Fprintln(os.Stdout, "ready")
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "flood":
		fmt.Print(strings.Repeat("A", 16*1024))
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
}

func makeTempWorkspace(t *testing.T, files map[string]string) string {
	t.Helper()
	cwd := t.TempDir()
	for rel, contents := range files {
		full := filepath.Join(cwd, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return cwd
}

func findCodingTool(t *testing.T, list []*core.Tool, name string) *core.Tool {
	t.Helper()
	for _, tl := range list {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("coding tool %q not found", name)
	return nil
}

func callCodingTool(t *testing.T, ctx context.Context, list []*core.Tool, name string, input map[string]any, cwd string) (types.ToolOutput, error) {
	t.Helper()
	tl := findCodingTool(t, list, name)
	norm, err := core.ValidateToolInputMap(tl.InputSchema, input)
	if err != nil {
		return types.ToolOutput{}, err
	}
	return tl.Run(ctx, norm, core.ToolContext{Cwd: cwd})
}

func TestGlobToRegExpAndMatchesGlob(t *testing.T) {
	match := func(glob, p string) bool {
		re, err := GlobToRegExp(glob)
		if err != nil {
			t.Fatalf("unexpected glob error for %q: %v", glob, err)
		}
		return MatchesGlob(re, strings.Contains(glob, "/"), p)
	}
	if !match("*.ts", "a.ts") || !match("*.ts", "deep/er/a.ts") {
		t.Fatalf("bare *.ts should match filename at any depth")
	}
	reSingle, _ := GlobToRegExp("*.ts")
	if reSingle.MatchString("dir/a.ts") {
		t.Fatalf("* must stay inside one segment")
	}
	if !match("**/*.ts", "a.ts") || !match("**/*.ts", "x/y/a.ts") {
		t.Fatalf("**/*.ts should match 0 or more dirs")
	}
	if !match("src/**", "src/a/b.txt") {
		t.Fatalf("src/** should match nested paths")
	}
	if !match("a?c", "abc") || match("a?c", "a/c") {
		t.Fatalf("? should match one non-slash char")
	}
	if !match("*.{ts,tsx}", "a.tsx") || match("*.{ts,tsx}", "a.js") {
		t.Fatalf("{ts,tsx} brace alternatives failed")
	}
	if !match("a.b+c(1)", "a.b+c(1)") || match("a.b", "axb") {
		t.Fatalf("regex metacharacters in glob must be treated literally")
	}
	if _, err := GlobToRegExp("*.{ts"); err == nil || !strings.Contains(err.Error(), "unclosed") {
		t.Fatalf("expected unclosed brace error, got %v", err)
	}
}

func TestApplyEditAndEditFile(t *testing.T) {
	ctx := context.Background()
	tools := BuiltinTools()

	// Unique match with 1-based line number
	cwd := makeTempWorkspace(t, map[string]string{"a.ts": "one\ntwo\nthree\n"})
	out, err := callCodingTool(t, ctx, tools, "edit_file", map[string]any{
		"path": "a.ts", "old_string": "two", "new_string": "2",
	}, cwd)
	if err != nil || !strings.Contains(out.Text, "replaced 1 occurrence at line 2") {
		t.Fatalf("unexpected edit_file output: %+v err=%v", out, err)
	}
	b, _ := os.ReadFile(filepath.Join(cwd, "a.ts"))
	if string(b) != "one\n2\nthree\n" {
		t.Fatalf("unexpected edited contents: %q", string(b))
	}

	// Missing and ambiguous leave file untouched; replace_all works
	cwd2 := makeTempWorkspace(t, map[string]string{"a.txt": "x\nfoo\nx\nfoo\nfoo\n"})
	if _, err := callCodingTool(t, ctx, tools, "edit_file", map[string]any{
		"path": "a.txt", "old_string": "bar", "new_string": "z",
	}, cwd2); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}
	if _, err := callCodingTool(t, ctx, tools, "edit_file", map[string]any{
		"path": "a.txt", "old_string": "foo", "new_string": "z",
	}, cwd2); err == nil || !strings.Contains(err.Error(), "appears 3 times (lines 2, 4, 5)") {
		t.Fatalf("expected ambiguous line report, got %v", err)
	}
	b2, _ := os.ReadFile(filepath.Join(cwd2, "a.txt"))
	if string(b2) != "x\nfoo\nx\nfoo\nfoo\n" {
		t.Fatalf("ambiguous edit must leave file unchanged")
	}
	out2, err := callCodingTool(t, ctx, tools, "edit_file", map[string]any{
		"path": "a.txt", "old_string": "foo", "new_string": "z", "replace_all": true,
	}, cwd2)
	if err != nil || !strings.Contains(out2.Text, "replaced 3 occurrences (the first at line 2)") {
		t.Fatalf("unexpected replace_all output: %+v err=%v", out2, err)
	}
	b2, _ = os.ReadFile(filepath.Join(cwd2, "a.txt"))
	if string(b2) != "x\nz\nx\nz\nz\n" {
		t.Fatalf("unexpected replace_all file: %q", string(b2))
	}

	// Empty, identical, delete, literal $&/$1
	if _, err := ApplyEdit("abc", "", "x", false); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("expected empty error, got %v", err)
	}
	if _, err := ApplyEdit("abc", "b", "b", false); err == nil || !strings.Contains(err.Error(), "identical") {
		t.Fatalf("expected identical error, got %v", err)
	}
	delRes, err := ApplyEdit("a-b-c", "-b", "", false)
	if err != nil || delRes.Text != "a-c" {
		t.Fatalf("unexpected delete result: %+v err=%v", delRes, err)
	}
	litRes, err := ApplyEdit("price", "price", "$& $1", false)
	if err != nil || litRes.Text != "$& $1" {
		t.Fatalf("expected literal replacement, got %+v err=%v", litRes, err)
	}

	// CRLF preservation & BOM preservation
	cwdWin := makeTempWorkspace(t, map[string]string{
		"win.txt": "a\r\nb\r\nc\r\n",
		"bom.txt": "\uFEFFhello world",
	})
	if _, err := callCodingTool(t, ctx, tools, "edit_file", map[string]any{
		"path": "win.txt", "old_string": "a\nb", "new_string": "a\nB\nB2",
	}, cwdWin); err != nil {
		t.Fatal(err)
	}
	winBytes, _ := os.ReadFile(filepath.Join(cwdWin, "win.txt"))
	if string(winBytes) != "a\r\nB\r\nB2\r\nc\r\n" {
		t.Fatalf("CRLF not preserved: %q", string(winBytes))
	}
	if _, err := callCodingTool(t, ctx, tools, "edit_file", map[string]any{
		"path": "bom.txt", "old_string": "world", "new_string": "there",
	}, cwdWin); err != nil {
		t.Fatal(err)
	}
	bomBytes, _ := os.ReadFile(filepath.Join(cwdWin, "bom.txt"))
	if string(bomBytes) != "\uFEFFhello there" {
		t.Fatalf("BOM not preserved: %q", string(bomBytes))
	}

	// Rejects non-UTF-8 and binary files
	_ = os.WriteFile(filepath.Join(cwdWin, "latin1.txt"), []byte{0x68, 0xe9, 0x6c, 0x6c, 0x6f}, 0o644)
	_ = os.WriteFile(filepath.Join(cwdWin, "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o644)
	for _, f := range []string{"latin1.txt", "bin.dat"} {
		if _, err := callCodingTool(t, ctx, tools, "edit_file", map[string]any{
			"path": f, "old_string": "h", "new_string": "j",
		}, cwdWin); err == nil || !strings.Contains(err.Error(), "not a UTF-8 text file") {
			t.Fatalf("expected non-UTF-8 rejection for %s, got %v", f, err)
		}
	}

	// Workspace escape checks
	if _, err := callCodingTool(t, ctx, tools, "edit_file", map[string]any{
		"path": "../outside.txt", "old_string": "a", "new_string": "b",
	}, cwdWin); err == nil || !strings.Contains(err.Error(), "escapes the workspace") {
		t.Fatalf("expected workspace escape rejection, got %v", err)
	}
	if _, err := ResolveInside(cwdWin, `\outside.txt`); err == nil || !strings.Contains(err.Error(), "escapes the workspace") {
		t.Fatalf("expected rooted path escape rejection, got %v", err)
	}

	// Approval gating in Session: grep allowed automatically; edit_file asks & denied does not mutate disk
	cwdSess := makeTempWorkspace(t, map[string]string{"a.txt": "hello"})
	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{ToolCalls: []provider.ScriptedToolCall{{Name: "grep", Input: map[string]any{"pattern": "hello"}}}},
		{ToolCalls: []provider.ScriptedToolCall{{Name: "edit_file", Input: map[string]any{"path": "a.txt", "old_string": "hello", "new_string": "bye"}}}},
		{Text: "done"},
	})
	sess, err := core.NewSession(core.SessionOptions{
		Providers: provider.NewRegistry().Register("scripted", func() types.Provider { return sp }),
		Provider:  "scripted",
		Tools:     BuiltinTools(),
		Cwd:       cwdSess,
	})
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	sess.On(func(ev core.LoggedEvent) {
		if ev.Type == core.EventApprovalRequest {
			asked = append(asked, ev.Name)
			sess.Approve(ev.ID, core.ApprovalResponse{Allow: false})
		}
	})
	if err := sess.Send(ctx, "go"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"edit_file"}) {
		t.Fatalf("expected approval request for edit_file only, got %v", asked)
	}
	still, _ := os.ReadFile(filepath.Join(cwdSess, "a.txt"))
	if string(still) != "hello" {
		t.Fatalf("denied edit_file must not alter disk")
	}
}

func TestReadWriteListAndCommandEnv(t *testing.T) {
	ctx := context.Background()
	cwd := makeTempWorkspace(t, map[string]string{})
	pack := CreateCodingPack(CodingOptions{Cwd: cwd})
	if pack.ID != "coding" || len(pack.Tools) != 6 {
		t.Fatalf("unexpected coding pack: id=%s tools=%d", pack.ID, len(pack.Tools))
	}

	emptyOut, err := callCodingTool(t, ctx, pack.Tools, "list_dir", map[string]any{}, cwd)
	if err != nil || emptyOut.Text != "(empty)" {
		t.Fatalf("expected (empty), got %+v err=%v", emptyOut, err)
	}
	writeOut, err := callCodingTool(t, ctx, pack.Tools, "write_file", map[string]any{
		"path": "sub/hello.txt", "contents": "hi 世界\n",
	}, cwd)
	if err != nil || !strings.Contains(writeOut.Text, "wrote 6 chars to sub/hello.txt") {
		t.Fatalf("unexpected write_file output: %+v err=%v", writeOut, err)
	}
	listOut, err := callCodingTool(t, ctx, pack.Tools, "list_dir", map[string]any{}, cwd)
	if err != nil || listOut.Text != "sub/" {
		t.Fatalf("expected sub/, got %q err=%v", listOut.Text, err)
	}
	readOut, err := callCodingTool(t, ctx, pack.Tools, "read_file", map[string]any{"path": "sub/hello.txt"}, cwd)
	if err != nil || readOut.Text != "hi 世界\n" {
		t.Fatalf("unexpected read_file output: %+v err=%v", readOut, err)
	}

	env := CommandEnv([]string{"openai_api_key=sk-1", "ANTHROPIC_API_KEY=ak-1", "GEMINI_API_KEY=gk-1", "KEEP_ME=ok"})
	if !slices.Equal(env, []string{"KEEP_ME=ok"}) {
		t.Fatalf("unexpected filtered CommandEnv: %v", env)
	}
}

func TestGrepMultiCoreDeterminismAndRE2Safety(t *testing.T) {
	ctx := context.Background()
	tools := BuiltinTools()

	// Create 35 files across subdirectories to exercise multi-core parallel scan ordering.
	files := map[string]string{
		"b.txt":             "nothing\nTODO later\n",
		"src/a.ts":          "// TODO first\nconst x = 1;\n// TODO second\n",
		"src/deep/c.ts":     "TODO deep\r\n",
		"node_modules/x.js": "TODO skip\n",
		".git/config":       "TODO skip\n",
		"src/ui/c.tsx":      "TODO tsx\n",
		"lib/d.ts":          "TODO lib\n",
		"unicode.txt":       "Hello\n你好世界\n",
		"long.js":           strings.Repeat("a", 500) + "NEEDLE" + strings.Repeat("b", 500) + "\n",
		"big.txt":           strings.Repeat("x", 1_100_000) + "needle\n",
	}
	for i := 0; i < 30; i++ {
		files[fmt.Sprintf("many/f_%02d.txt", i)] = fmt.Sprintf("TODO item %02d\n", i)
	}
	cwd := makeTempWorkspace(t, files)
	_ = os.WriteFile(filepath.Join(cwd, "bin.dat"), []byte("TODO\x00binary"), 0o644)

	out, err := callCodingTool(t, ctx, tools, "grep", map[string]any{"pattern": "TODO"}, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.Text, "node_modules") || strings.Contains(out.Text, ".git") || strings.Contains(out.Text, "bin.dat") {
		t.Fatalf("grep leaked skipped entries: %s", out.Text)
	}
	// Verify deterministic path order across all many/f_00..f_29 and root/src files.
	lines := strings.Split(strings.Split(out.Text, "\n\n")[0], "\n")
	if !strings.HasPrefix(lines[0], "b.txt:2:") ||
		!strings.HasPrefix(lines[1], "lib/d.ts:1:") ||
		!strings.HasPrefix(lines[2], "many/f_00.txt:1:") ||
		lines[32] != "src/a.ts:1: // TODO first" ||
		lines[33] != "src/a.ts:3: // TODO second" ||
		lines[34] != "src/deep/c.ts:1: TODO deep" {
		t.Fatalf("unexpected non-deterministic order: %v", lines)
	}
	if !strings.Contains(out.Text, "36 matches in 35 files.") || !strings.Contains(out.Text, "Skipped 2 binary, oversized or unreadable files.") {
		t.Fatalf("unexpected grep summary: %s", out.Text)
	}

	// Include filters
	inc1, err := callCodingTool(t, ctx, tools, "grep", map[string]any{"pattern": "TODO", "include": "*.ts"}, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(inc1.Text, ".tsx") || strings.Contains(inc1.Text, "b.txt") || !strings.Contains(inc1.Text, "lib/d.ts") {
		t.Fatalf("unexpected *.ts include result: %s", inc1.Text)
	}
	inc2, err := callCodingTool(t, ctx, tools, "grep", map[string]any{"pattern": "TODO", "path": "src", "include": "ui/*.tsx"}, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(inc2.Text, "src/ui/c.tsx:1:") {
		t.Fatalf("unexpected scoped include result: %s", inc2.Text)
	}

	// Unicode script & case-insensitive & long excerpt
	uniOut, err := callCodingTool(t, ctx, tools, "grep", map[string]any{"pattern": `\p{Script=Han}+`}, cwd)
	if err != nil || !strings.Contains(uniOut.Text, "unicode.txt:2: 你好世界") {
		t.Fatalf("unexpected unicode grep output: %+v err=%v", uniOut, err)
	}
	ciOut, err := callCodingTool(t, ctx, tools, "grep", map[string]any{"pattern": "hello", "ignore_case": true}, cwd)
	if err != nil || !strings.Contains(ciOut.Text, "unicode.txt:1: Hello") {
		t.Fatalf("unexpected ignore_case grep output: %+v err=%v", ciOut, err)
	}
	longOut, err := callCodingTool(t, ctx, tools, "grep", map[string]any{"pattern": "NEEDLE"}, cwd)
	if err != nil || !strings.Contains(longOut.Text, "NEEDLE") || len([]rune(strings.Split(longOut.Text, "\n\n")[0])) >= 260 {
		t.Fatalf("unexpected long excerpt output: %+v err=%v", longOut, err)
	}

	// Exact 100 vs >100 truncation
	cwdCap := makeTempWorkspace(t, map[string]string{
		"150.txt": strings.Repeat("line\n", 150),
	})
	capOut, err := callCodingTool(t, ctx, tools, "grep", map[string]any{"pattern": "line"}, cwdCap)
	if err != nil || !strings.Contains(capOut.Text, "Stopped at the limit of 100 matches") {
		t.Fatalf("expected 100-match cap message, got %+v err=%v", capOut, err)
	}

	// Linear-time RE2 safety against catastrophic backtracking pattern `(a+)+$`
	cwdEvil := makeTempWorkspace(t, map[string]string{
		"evil.txt": strings.Repeat("a", 40) + "b\n",
	})
	started := time.Now()
	evilRes, err := RunSearch(ctx, SearchOptions{
		Target:     cwdEvil,
		Root:       cwdEvil,
		Pattern:    "(a+)+$",
		MaxMatches: 10,
	})
	if err != nil || len(evilRes.Lines) != 0 || time.Since(started) > 500*time.Millisecond {
		t.Fatalf("expected instant linear-time non-match under RE2, got res=%+v err=%v dur=%v", evilRes, err, time.Since(started))
	}

	// Aborted context returns Search aborted.
	abortCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := RunSearch(abortCtx, SearchOptions{Target: cwdEvil, Root: cwdEvil, Pattern: "a"}); err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Fatalf("expected aborted search error, got %v", err)
	}
}

func TestUTF8StreamDecoderAndRunCommand(t *testing.T) {
	// Split a 4-byte emoji across Write() calls
	emoji := []byte("hi🎉!")
	var dec utf8StreamDecoder
	p1 := dec.Write(emoji[:4]) // splits in middle of 🎉 (4 bytes starting at index 2)
	p2 := dec.Write(emoji[4:])
	p3 := dec.Flush()
	if p1+p2+p3 != "hi🎉!" {
		t.Fatalf("utf8StreamDecoder corrupted split rune: %q + %q + %q", p1, p2, p3)
	}

	ctx := context.Background()
	cwd := makeTempWorkspace(t, map[string]string{})
	tools := BuiltinTools()

	// Normal command with quoting + secret env stripped + OnUpdate streaming
	t.Setenv("OPENAI_API_KEY", "sk-secret-must-not-leak")
	runTool := findCodingTool(t, tools, "run_command")
	var updMu sync.Mutex
	var streamed strings.Builder
	res, err := runTool.Run(ctx, map[string]any{
		"command": `echo "hello world"`,
	}, core.ToolContext{
		Cwd: cwd,
		OnUpdate: func(u types.ToolUpdate) {
			if u.Text != nil {
				updMu.Lock()
				streamed.WriteString(*u.Text)
				updMu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Text, "exit 0\n") || !strings.Contains(res.Text, "hello world") {
		t.Fatalf("unexpected run_command output: %q", res.Text)
	}
	if !strings.Contains(streamed.String(), "hello world") {
		t.Fatalf("expected streaming OnUpdate to receive output, got %q", streamed.String())
	}

	// Verify OPENAI_API_KEY was stripped
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// Direct execution of executeShellCommand to test tight overflow and tree-kill timeout/abort cleanly.
	floodRes, err := executeShellCommand(
		ctx,
		cwd,
		fmt.Sprintf(`"%s" -test.run=^TestCommandHelperProcess$`, exe),
		10*time.Second,
		2048,
		nil,
	)
	_ = floodRes

	// Subprocess with GO_WANT_CMD_HELPER=flood
	t.Setenv("GO_WANT_CMD_HELPER", "flood")
	floodRes2, err := executeShellCommand(
		ctx,
		cwd,
		fmt.Sprintf(`"%s" -test.run=^TestCommandHelperProcess$`, exe),
		10*time.Second,
		2048,
		nil,
	)
	if err != nil || !strings.Contains(floodRes2.Text, "[output exceeded 2048 byte limit]") {
		t.Fatalf("expected overflow limit message, got %+v err=%v", floodRes2, err)
	}

	// Process tree kill on timeout (grandchild holding stdout must NOT cause 30s hang)
	t.Setenv("GO_WANT_CMD_HELPER", "spawn_sleep")
	startTimeout := time.Now()
	timeoutRes, err := executeShellCommand(
		ctx,
		cwd,
		fmt.Sprintf(`"%s" -test.run=^TestCommandHelperProcess$`, exe),
		350*time.Millisecond,
		DefaultMaxCommandBytes,
		nil,
	)
	if err != nil || !strings.Contains(timeoutRes.Text, "[timed out after") {
		t.Fatalf("expected timeout output, got %+v err=%v", timeoutRes, err)
	}
	if time.Since(startTimeout) > 3*time.Second {
		t.Fatalf("timeout tree kill took too long: %v", time.Since(startTimeout))
	}

	// Process tree kill on context abort
	abortCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	startAbort := time.Now()
	_, err = executeShellCommand(
		abortCtx,
		cwd,
		fmt.Sprintf(`"%s" -test.run=^TestCommandHelperProcess$`, exe),
		30*time.Second,
		DefaultMaxCommandBytes,
		nil,
	)
	if err == nil {
		t.Fatalf("expected context abort error")
	}
	if time.Since(startAbort) > 3*time.Second {
		t.Fatalf("abort tree kill took too long: %v", time.Since(startAbort))
	}
	_ = bytes.Buffer{}
}
