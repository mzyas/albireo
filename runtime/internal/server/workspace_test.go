package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

func TestGitHookHelperProcess(t *testing.T) {
	marker := os.Getenv("GO_WANT_GIT_FSMONITOR_MARKER")
	if marker == "" {
		return
	}
	_ = os.WriteFile(marker, []byte("ran"), 0o644)
	os.Exit(0)
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

func runTestGit(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = cwd
	hideCmdWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func isolatedGitTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	return dir
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := isolatedGitTempDir(t)
	runTestGit(t, dir, "init", "-q")
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\ntwo\nthree\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "gone.txt"), []byte("bye\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "old-name.txt"), []byte("a long enough file\nso that git sees a rename\nwhen it moves\n"), 0o644)
	runTestGit(t, dir, "add", ".")
	runTestGit(t, dir, "commit", "-q", "-m", "first")
	return dir
}

func TestParseStatusAndRankPaths(t *testing.T) {
	raw := strings.Join([]string{
		"## main...origin/main [ahead 1]",
		" M src/a.ts",
		"M  staged.ts",
		"MM both.ts",
		"A  new.ts",
		" D removed.ts",
		"R  renamed-to.ts",
		"renamed-from.ts",
		"UU conflict.ts",
		"?? loose.ts",
		"",
	}, "\x00")

	res := ParseStatus(raw, "")
	if !res.Git || res.Branch != "main" || res.Detached == nil || *res.Detached {
		t.Fatalf("unexpected header parse: %+v", res)
	}
	byPath := make(map[string]ChangedFile, len(res.Files))
	for _, f := range res.Files {
		byPath[f.Path] = f
	}
	if byPath["src/a.ts"].Status != StatusModified || byPath["src/a.ts"].Staged || !byPath["src/a.ts"].Unstaged {
		t.Fatalf("unexpected src/a.ts: %+v", byPath["src/a.ts"])
	}
	if !byPath["staged.ts"].Staged || byPath["staged.ts"].Unstaged {
		t.Fatalf("unexpected staged.ts: %+v", byPath["staged.ts"])
	}
	if !byPath["both.ts"].Staged || !byPath["both.ts"].Unstaged {
		t.Fatalf("unexpected both.ts: %+v", byPath["both.ts"])
	}
	if byPath["new.ts"].Status != StatusAdded || byPath["removed.ts"].Status != StatusDeleted || byPath["conflict.ts"].Status != StatusConflicted {
		t.Fatalf("unexpected status flags: %+v", byPath)
	}
	if byPath["renamed-to.ts"].Status != StatusRenamed || byPath["renamed-to.ts"].From != "renamed-from.ts" {
		t.Fatalf("unexpected rename: %+v", byPath["renamed-to.ts"])
	}
	if byPath["loose.ts"].Status != StatusUntracked || byPath["loose.ts"].Staged || !byPath["loose.ts"].Unstaged {
		t.Fatalf("unexpected untracked: %+v", byPath["loose.ts"])
	}

	if r := ParseStatus("## No commits yet on trunk\x00", ""); r.Branch != "trunk" {
		t.Fatalf("unborn branch parse failed: %+v", r)
	}
	if r := ParseStatus("## HEAD (no branch)\x00", ""); r.Detached == nil || !*r.Detached {
		t.Fatalf("detached parse failed: %+v", r)
	}

	subRaw := strings.Join([]string{
		"## main",
		" M packages/app/src/a.ts",
		" M packages/app/b.ts",
		"R  packages/app/new.ts",
		"packages/app/old.ts",
		"",
	}, "\x00")
	sub := ParseStatus(subRaw, "packages/app/")
	var subPaths []string
	for _, f := range sub.Files {
		subPaths = append(subPaths, f.Path)
	}
	if !slices.Equal(subPaths, []string{"b.ts", "new.ts", "src/a.ts"}) || sub.Files[1].From != "old.ts" {
		t.Fatalf("subdir prefix stripping failed: %+v", sub)
	}

	var manyParts []string
	manyParts = append(manyParts, "## main")
	for i := 0; i < MaxChangedFiles+5; i++ {
		manyParts = append(manyParts, "?? f"+strconv.Itoa(i)+".txt")
	}
	manyParts = append(manyParts, "")
	capped := ParseStatus(strings.Join(manyParts, "\x00"), "")
	if len(capped.Files) != MaxChangedFiles || !capped.Truncated {
		t.Fatalf("expected cap=%d truncated=true, got len=%d trunc=%v", MaxChangedFiles, len(capped.Files), capped.Truncated)
	}

	paths := []string{"docs/readme-notes.md", "src/app.ts", "src/lib/app-state.ts", "README.md", "src/a/p/p.ts"}
	if got := RankPaths(paths, "readme", 2); !slices.Equal(got, []string{"README.md", "docs/readme-notes.md"}) {
		t.Fatalf("unexpected rank for readme: %v", got)
	}
	if got := RankPaths(paths, "SRC/LIB", 10); !slices.Equal(got, []string{"src/lib/app-state.ts"}) {
		t.Fatalf("unexpected rank for SRC/LIB: %v", got)
	}
	if got := RankPaths(paths, "app", 10); !slices.Contains(got, "src/a/p/p.ts") {
		t.Fatalf("expected subsequence match src/a/p/p.ts in %v", got)
	}
	if got := RankPaths(paths, "", 2); !slices.Equal(got, []string{"README.md", "docs/readme-notes.md"}) {
		t.Fatalf("empty query should prefer shallowest files: %v", got)
	}
}

func TestWorkspaceGitAndSecurity(t *testing.T) {
	requireGit(t)
	ctx := context.Background()

	// 1. Changes + subdir workspace + no-repo
	dir := initTestRepo(t)
	clean, err := NewWorkspace(dir).Changes(ctx)
	if err != nil || len(clean.Files) != 0 {
		t.Fatalf("expected clean changes, got %+v err=%v", clean, err)
	}
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\nTWO\nthree\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "fresh.txt"), []byte("brand new\n"), 0o644)
	_ = os.Remove(filepath.Join(dir, "gone.txt"))
	runTestGit(t, dir, "mv", "old-name.txt", "new-name.txt")
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "sub", "inner.txt"), []byte("inner\n"), 0o644)

	ws := NewWorkspace(dir)
	ch, err := ws.Changes(ctx)
	if err != nil || !ch.Git || ch.Branch == "" {
		t.Fatalf("unexpected changes header: %+v err=%v", ch, err)
	}
	byPath := make(map[string]ChangedFile, len(ch.Files))
	for _, f := range ch.Files {
		byPath[f.Path] = f
	}
	if byPath["a.txt"].Status != StatusModified || byPath["fresh.txt"].Status != StatusUntracked ||
		byPath["sub/inner.txt"].Status != StatusUntracked || byPath["gone.txt"].Status != StatusDeleted ||
		byPath["new-name.txt"].Status != StatusRenamed || byPath["new-name.txt"].From != "old-name.txt" {
		t.Fatalf("unexpected git changes: %+v", byPath)
	}

	// Subdir workspace isolation
	subDir := filepath.Join(dir, "pkg")
	_ = os.MkdirAll(subDir, 0o755)
	_ = os.WriteFile(filepath.Join(subDir, "in.txt"), []byte("x\n"), 0o644)
	runTestGit(t, dir, "add", "pkg/in.txt")
	runTestGit(t, dir, "commit", "-q", "-m", "pkg")
	_ = os.WriteFile(filepath.Join(subDir, "in.txt"), []byte("y\n"), 0o644)

	subWs := NewWorkspace(subDir)
	subCh, err := subWs.Changes(ctx)
	if err != nil || len(subCh.Files) != 1 || subCh.Files[0].Path != "in.txt" {
		t.Fatalf("subdir workspace leaked parent paths: %+v err=%v", subCh, err)
	}
	subDiff, err := subWs.Diff(ctx, "in.txt", "")
	if err != nil || !strings.Contains(subDiff.Diff, "+y") {
		t.Fatalf("unexpected subdir diff: %+v err=%v", subDiff, err)
	}

	// Outside repo -> no-repo
	nonRepo := isolatedGitTempDir(t)
	noRepoCh, err := NewWorkspace(nonRepo).Changes(ctx)
	if err != nil || noRepoCh.Git || noRepoCh.Reason != "no-repo" {
		t.Fatalf("expected no-repo, got %+v err=%v", noRepoCh, err)
	}

	// 2. Diff (modified, staged+unstaged, untracked, deleted, renamed, no-commit, truncation, path escape, literal pathspec)
	diffDir := initTestRepo(t)
	_ = os.WriteFile(filepath.Join(diffDir, "a.txt"), []byte("one\nTWO\nthree\n"), 0o644)
	_ = os.WriteFile(filepath.Join(diffDir, "fresh.txt"), []byte("brand new\n"), 0o644)
	_ = os.Remove(filepath.Join(diffDir, "gone.txt"))
	runTestGit(t, diffDir, "mv", "old-name.txt", "new-name.txt")
	diffWs := NewWorkspace(diffDir)

	dMod, err := diffWs.Diff(ctx, "a.txt", "")
	if err != nil || !strings.Contains(dMod.Diff, "-two") || !strings.Contains(dMod.Diff, "+TWO") {
		t.Fatalf("unexpected modified diff: %+v err=%v", dMod, err)
	}
	runTestGit(t, diffDir, "add", "a.txt")
	_ = os.WriteFile(filepath.Join(diffDir, "a.txt"), []byte("one\nTWO\nthree\nfour\n"), 0o644)
	dBoth, err := diffWs.Diff(ctx, "a.txt", "")
	if err != nil || !strings.Contains(dBoth.Diff, "+TWO") || !strings.Contains(dBoth.Diff, "+four") {
		t.Fatalf("expected staged+unstaged diff, got %+v err=%v", dBoth, err)
	}
	dUntracked, err := diffWs.Diff(ctx, "fresh.txt", "")
	if err != nil || !strings.Contains(dUntracked.Diff, "+brand new") {
		t.Fatalf("expected untracked diff, got %+v err=%v", dUntracked, err)
	}
	dDel, err := diffWs.Diff(ctx, "gone.txt", "")
	if err != nil || !strings.Contains(dDel.Diff, "-bye") {
		t.Fatalf("expected deleted diff, got %+v err=%v", dDel, err)
	}
	dRen, err := diffWs.Diff(ctx, "new-name.txt", "old-name.txt")
	if err != nil || !strings.Contains(dRen.Diff, "rename from old-name.txt") {
		t.Fatalf("expected rename diff, got %+v err=%v", dRen, err)
	}
	litDiff, err := diffWs.Diff(ctx, ":(top)a.txt", "")
	if err != nil || litDiff.Diff != "" {
		t.Fatalf("expected literal pathspec empty diff, got %+v err=%v", litDiff, err)
	}

	// Path escapes must be rejected without echoing the path
	for _, bad := range []string{"../secret-name", "..", "", "sub/../../x", filepath.Join(filepath.Dir(diffDir), "secret-name")} {
		if _, err := diffWs.Diff(ctx, bad, ""); err == nil || strings.Contains(err.Error(), "secret-name") {
			t.Fatalf("diff path check failed for %q: err=%v", bad, err)
		}
		if _, err := diffWs.Preview(ctx, bad); err == nil || strings.Contains(err.Error(), "secret-name") {
			t.Fatalf("preview path check failed for %q: err=%v", bad, err)
		}
	}

	// Huge diff truncation at newline boundary
	bigLine := strings.Repeat("0123456789", 9) + "\n"
	_ = os.WriteFile(filepath.Join(diffDir, "big.txt"), []byte(strings.Repeat(bigLine, 5000)), 0o644)
	dBig, err := diffWs.Diff(ctx, "big.txt", "")
	if err != nil || !dBig.Truncated || len([]rune(dBig.Diff)) > MaxDiffChars || !strings.HasSuffix(dBig.Diff, "\n") {
		t.Fatalf("unexpected big diff truncation: len=%d trunc=%v err=%v", len([]rune(dBig.Diff)), dBig.Truncated, err)
	}

	// Unborn commit repo
	unbornDir := isolatedGitTempDir(t)
	runTestGit(t, unbornDir, "init", "-q")
	_ = os.WriteFile(filepath.Join(unbornDir, "first.txt"), []byte("hello\n"), 0o644)
	_ = os.WriteFile(filepath.Join(unbornDir, "second.txt"), []byte("world\n"), 0o644)
	runTestGit(t, unbornDir, "add", "first.txt")
	uWs := NewWorkspace(unbornDir)
	if df1, err := uWs.Diff(ctx, "first.txt", ""); err != nil || !strings.Contains(df1.Diff, "+hello") {
		t.Fatalf("unborn staged diff failed: %+v err=%v", df1, err)
	}
	if df2, err := uWs.Diff(ctx, "second.txt", ""); err != nil || !strings.Contains(df2.Diff, "+world") {
		t.Fatalf("unborn untracked diff failed: %+v err=%v", df2, err)
	}

	// 3. Security control: core.fsmonitor MUST NOT execute under Workspace.Changes / Workspace.Diff
	hookDir := initTestRepo(t)
	marker := filepath.Join(filepath.Dir(hookDir), "fsmon-marker-"+filepath.Base(hookDir))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_WANT_GIT_FSMONITOR_MARKER", marker)
	monCmd := fmt.Sprintf("%q -test.run=^TestGitHookHelperProcess$", filepath.ToSlash(exe))
	runTestGit(t, hookDir, "config", "core.fsmonitor", monCmd)

	// Control check: bare git status invokes fsmonitor
	cmdControl := exec.Command("git", "status")
	cmdControl.Dir = hookDir
	hideCmdWindow(cmdControl)
	_ = cmdControl.Run()
	if _, serr := os.Stat(marker); serr == nil {
		_ = os.Remove(marker)
		_ = os.WriteFile(filepath.Join(hookDir, "a.txt"), []byte("changed\n"), 0o644)
		hookWs := NewWorkspace(hookDir)
		if _, err := hookWs.Changes(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := hookWs.Diff(ctx, "a.txt", ""); err != nil {
			t.Fatal(err)
		}
		if _, serr2 := os.Stat(marker); serr2 == nil {
			t.Fatalf("core.fsmonitor executed despite safety flags!")
		}
	}

	// 4. Files (tracked/untracked/ignored/deleted + fallback walk without git)
	filesDir := initTestRepo(t)
	_ = os.WriteFile(filepath.Join(filesDir, ".gitignore"), []byte("dist/\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(filesDir, "dist"), 0o755)
	_ = os.WriteFile(filepath.Join(filesDir, "dist", "bundle.js"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(filesDir, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(filesDir, "src", "app.ts"), []byte("x"), 0o644)
	_ = os.Remove(filepath.Join(filesDir, "gone.txt"))

	fl, err := NewWorkspace(filesDir).Files(ctx, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fl.Files, "a.txt") ||
		!slices.Contains(fl.Files, "src/app.ts") ||
		slices.Contains(fl.Files, "gone.txt") ||
		slices.Contains(fl.Files, "dist/bundle.js") {
		t.Fatalf("unexpected Files listing: %+v", fl)
	}

	_ = os.MkdirAll(filepath.Join(nonRepo, "node_modules", "dep"), 0o755)
	_ = os.WriteFile(filepath.Join(nonRepo, "node_modules", "dep", "index.js"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(nonRepo, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(nonRepo, "src", "main.ts"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(nonRepo, "top.txt"), []byte("x"), 0o644)
	nonGitFiles, err := NewWorkspace(nonRepo).Files(ctx, "", 100)
	if err != nil || !slices.Equal(nonGitFiles.Files, []string{"top.txt", "src/main.ts"}) {
		t.Fatalf("fallback walk failed: %+v err=%v", nonGitFiles, err)
	}

	// 5. Preview (UTF-8, binary, 200KB cap, .git/ block, folder, missing, symlink escape)
	prevDir := isolatedGitTempDir(t)
	outsideDir := isolatedGitTempDir(t)
	_ = os.WriteFile(filepath.Join(prevDir, "note.txt"), []byte("héllo\n"), 0o644)
	_ = os.WriteFile(filepath.Join(prevDir, "blob.bin"), []byte{1, 2, 0, 3, 4}, 0o644)
	_ = os.WriteFile(filepath.Join(prevDir, "big.txt"), []byte(strings.Repeat("x", 250_000)), 0o644)
	_ = os.MkdirAll(filepath.Join(prevDir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(prevDir, ".git", "config"), []byte("[remote]\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(prevDir, "folder"), 0o755)

	pWs := NewWorkspace(prevDir)
	p1, err := pWs.Preview(ctx, "note.txt")
	if err != nil || p1.Content != "héllo\n" || p1.Binary || p1.Size != 7 || p1.Truncated {
		t.Fatalf("unexpected note preview: %+v err=%v", p1, err)
	}
	pBin, err := pWs.Preview(ctx, "blob.bin")
	if err != nil || !pBin.Binary || pBin.Content != "" {
		t.Fatalf("expected binary flag, got %+v err=%v", pBin, err)
	}
	pBig, err := pWs.Preview(ctx, "big.txt")
	if err != nil || !pBig.Truncated || pBig.Size != 250_000 || len(pBig.Content) != MaxPreviewBytes {
		t.Fatalf("expected truncated preview at %d bytes, got len=%d size=%d trunc=%v err=%v", MaxPreviewBytes, len(pBig.Content), pBig.Size, pBig.Truncated, err)
	}
	var we *WorkspaceError
	if _, err := pWs.Preview(ctx, ".git/config"); !errors.As(err, &we) || we.Code != WorkspaceErrInvalid {
		t.Fatalf("expected invalid on .git/config, got %v", err)
	}
	if _, err := pWs.Preview(ctx, "folder"); !errors.As(err, &we) || we.Code != WorkspaceErrInvalid {
		t.Fatalf("expected invalid on folder, got %v", err)
	}
	if _, err := pWs.Preview(ctx, "missing.txt"); !errors.As(err, &we) || we.Code != WorkspaceErrNotFound {
		t.Fatalf("expected not_found on missing file, got %v", err)
	}
	_ = os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("top secret"), 0o644)
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(prevDir, "link.txt")); err == nil {
		if _, err := pWs.Preview(ctx, "link.txt"); !errors.As(err, &we) || we.Code != WorkspaceErrInvalid {
			t.Fatalf("expected symlink escape rejection, got %v", err)
		}
	}
}

func makeServerScriptedRegistry(p types.Provider) *provider.Registry {
	return provider.NewRegistry().Register(p.ID(), func() types.Provider { return p })
}

func assertSnapshotJSONTypes(t *testing.T, ch Changes) {
	t.Helper()
	b, err := json.Marshal(ch)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Git && !strings.Contains(string(b), `"detached"`) {
		t.Fatalf("expected detached field when git=true: %s", string(b))
	}
}

var _ = (*core.Session)(nil)
