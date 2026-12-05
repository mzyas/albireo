package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/tools"
)

// WorkspaceErrorCode classifies user-facing read-only workspace errors.
type WorkspaceErrorCode string

const (
	WorkspaceErrInvalid  WorkspaceErrorCode = "invalid"
	WorkspaceErrNotFound WorkspaceErrorCode = "not_found"
)

// WorkspaceError is returned by read-only Workspace operations with safe non-leaking messages.
type WorkspaceError struct {
	Code    WorkspaceErrorCode
	Message string
}

func (e *WorkspaceError) Error() string {
	return e.Message
}

const (
	MaxChangedFiles = 1000
	MaxDiffChars    = 200_000
	MaxPreviewBytes = 200_000
	MaxListedFiles  = 20_000

	filesTTL     = 3 * time.Second
	gitTimeout   = 10 * time.Second
	gitMaxOutput = 4_000_000
)

var (
	gitSafetyArgs = []string{
		"--no-optional-locks",
		"--literal-pathspecs",
		"-c", "core.fsmonitor=false",
		"-c", "core.quotepath=false",
	}
	diffFlags = []string{
		"--no-ext-diff",
		"--no-textconv",
		"--no-color",
		"--find-renames",
	}
	errGitMissing = errors.New("git binary not found")
)

type gitResult struct {
	stdout string
	code   int
}

func gitEnv() []string {
	base := tools.CommandEnv(nil)
	overrides := map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_PAGER":           "cat",
		"LC_ALL":              "C",
	}
	type item struct{ k, v string }
	norm := func(s string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(s)
		}
		return s
	}
	idx := make(map[string]int, len(base))
	items := make([]item, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		nk := norm(k)
		if pos, exists := idx[nk]; exists {
			items[pos] = item{k, v}
		} else {
			idx[nk] = len(items)
			items = append(items, item{k, v})
		}
	}
	for k, v := range overrides {
		nk := norm(k)
		if pos, exists := idx[nk]; exists {
			items[pos] = item{k, v}
		} else {
			idx[nk] = len(items)
			items = append(items, item{k, v})
		}
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.k + "=" + it.v
	}
	return out
}

func runGit(ctx context.Context, cwd string, args []string, okCodes ...int) (gitResult, error) {
	if len(okCodes) == 0 {
		okCodes = []int{0}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	fullArgs := make([]string, 0, len(gitSafetyArgs)+len(args))
	fullArgs = append(fullArgs, gitSafetyArgs...)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(cmdCtx, "git", fullArgs...)
	cmd.Dir = cwd
	cmd.Env = gitEnv()
	cmd.Stderr = io.Discard
	hideCmdWindow(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return gitResult{}, errGitMissing
		}
		return gitResult{}, errors.New("git failed")
	}

	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return gitResult{}, errGitMissing
		}
		return gitResult{}, errors.New("git failed")
	}

	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	capped := false
	for {
		n, rerr := stdoutPipe.Read(chunk)
		if n > 0 {
			remain := gitMaxOutput - buf.Len()
			if n > remain {
				if remain > 0 {
					buf.Write(chunk[:remain])
				}
				capped = true
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				break
			}
			buf.Write(chunk[:n])
		}
		if rerr != nil {
			break
		}
	}

	waitErr := cmd.Wait()
	if capped {
		return gitResult{stdout: buf.String(), code: 0}, nil
	}
	if waitErr == nil {
		return gitResult{stdout: buf.String(), code: 0}, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) && slices.Contains(okCodes, exitErr.ExitCode()) {
		return gitResult{stdout: buf.String(), code: exitErr.ExitCode()}, nil
	}
	return gitResult{}, errors.New("git failed")
}

func repoPrefix(ctx context.Context, cwd string) (string, bool, error) {
	res, err := runGit(ctx, cwd, []string{"rev-parse", "--show-prefix"}, 0, 128)
	if err != nil {
		if errors.Is(err, errGitMissing) {
			return "", false, errGitMissing
		}
		return "", false, err
	}
	if res.code != 0 {
		return "", false, nil
	}
	return strings.TrimSpace(res.stdout), true, nil
}

func gitInstalled(ctx context.Context) bool {
	wd, err := os.Getwd()
	if err != nil {
		wd = "."
	}
	_, err = runGit(ctx, wd, []string{"--version"}, 0)
	return err == nil
}

func parseBranch(line string) (branch string, detached bool) {
	if strings.HasPrefix(line, "HEAD (no branch)") {
		return "", true
	}
	const unborn1 = "No commits yet on "
	const unborn2 = "Initial commit on "
	if strings.HasPrefix(line, unborn1) {
		return strings.TrimPrefix(line, unborn1), false
	}
	if strings.HasPrefix(line, unborn2) {
		return strings.TrimPrefix(line, unborn2), false
	}
	left, _, _ := strings.Cut(line, "...")
	name, _, _ := strings.Cut(left, " [")
	return name, false
}

func statusOf(x, y byte) ChangeStatus {
	if x == 'U' || y == 'U' || (x == 'A' && y == 'A') || (x == 'D' && y == 'D') {
		return StatusConflicted
	}
	if x == '?' && y == '?' {
		return StatusUntracked
	}
	if x == 'A' || x == 'C' {
		return StatusAdded
	}
	if x == 'R' {
		return StatusRenamed
	}
	if x == 'D' || y == 'D' {
		return StatusDeleted
	}
	return StatusModified
}

// ParseStatus parses `git status --porcelain=v1 -z --branch` output into Changes.
func ParseStatus(raw, prefix string) Changes {
	parts := strings.Split(raw, "\x00")
	out := Changes{
		Git:   true,
		Files: []ChangedFile{},
	}
	i := 0
	if len(parts) > 0 && strings.HasPrefix(parts[0], "## ") {
		branch, detached := parseBranch(strings.TrimPrefix(parts[0], "## "))
		out.Branch = branch
		det := detached
		out.Detached = &det
		i = 1
	}
	inside := func(p string) string {
		if prefix != "" && strings.HasPrefix(p, prefix) {
			return strings.TrimPrefix(p, prefix)
		}
		return p
	}
	for i < len(parts) {
		rec := parts[i]
		i++
		if len(rec) < 4 {
			continue
		}
		x := rec[0]
		y := rec[1]
		file := ChangedFile{
			Path:     inside(rec[3:]),
			Status:   statusOf(x, y),
			Staged:   x != ' ' && x != '?' && x != '!',
			Unstaged: y != ' ' && y != '!',
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			var from string
			if i < len(parts) {
				from = parts[i]
				i++
			}
			if from != "" {
				file.From = inside(from)
			}
		}
		if file.Status == StatusUntracked {
			file.Staged = false
			file.Unstaged = true
		}
		if len(out.Files) >= MaxChangedFiles {
			out.Truncated = true
			continue
		}
		out.Files = append(out.Files, file)
	}
	sort.Slice(out.Files, func(a, b int) bool {
		return out.Files[a].Path < out.Files[b].Path
	})
	return out
}

func isSubsequence(text, query string) bool {
	j := 0
	q := []rune(query)
	if len(q) == 0 {
		return true
	}
	for _, r := range text {
		if r == q[j] {
			j++
			if j == len(q) {
				return true
			}
		}
	}
	return false
}

// RankPaths scores and sorts workspace paths matching query (case-insensitive), closest match first.
func RankPaths(paths []string, query string, limit int) []string {
	if limit <= 0 {
		return []string{}
	}
	q := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(query)), `\`, "/")
	if q == "" {
		sorted := append([]string(nil), paths...)
		sort.Slice(sorted, func(i, j int) bool {
			di := strings.Count(sorted[i], "/") + 1
			dj := strings.Count(sorted[j], "/") + 1
			if di != dj {
				return di < dj
			}
			return sorted[i] < sorted[j]
		})
		if len(sorted) > limit {
			sorted = sorted[:limit]
		}
		if sorted == nil {
			return []string{}
		}
		return sorted
	}

	type scoredPath struct {
		path  string
		score int
	}
	var scored []scoredPath
	for _, p := range paths {
		lower := strings.ToLower(p)
		name := lower
		if slash := strings.LastIndexByte(lower, '/'); slash >= 0 {
			name = lower[slash+1:]
		}
		var score int
		switch {
		case name == q:
			score = 0
		case strings.HasPrefix(name, q):
			score = 1
		case strings.Contains(name, q):
			score = 2
		case strings.Contains(lower, q):
			score = 3
		case isSubsequence(lower, q):
			score = 4
		default:
			continue
		}
		scored = append(scored, scoredPath{path: p, score: score})
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score < scored[j].score
		}
		if len(scored[i].path) != len(scored[j].path) {
			return len(scored[i].path) < len(scored[j].path)
		}
		return scored[i].path < scored[j].path
	})
	if len(scored) > limit {
		scored = scored[:limit]
	}
	out := make([]string, len(scored))
	for i, s := range scored {
		out[i] = s.path
	}
	return out
}

func walkWorkspaceFiles(root string) []string {
	var found []string
	queue := []string{""}
	skip := map[string]struct{}{".git": {}, "node_modules": {}}

	for len(queue) > 0 && len(found) < MaxListedFiles {
		dir := queue[0]
		queue = queue[1:]
		fullDir := root
		if dir != "" {
			fullDir = filepath.Join(root, filepath.FromSlash(dir))
		}
		entries, err := os.ReadDir(fullDir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.Type()&os.ModeSymlink != 0 {
				continue
			}
			full := filepath.Join(fullDir, ent.Name())
			linfo, err := os.Lstat(full)
			if err != nil {
				continue
			}
			rel := ent.Name()
			if dir != "" {
				rel = dir + "/" + ent.Name()
			}
			if linfo.Mode()&os.ModeType == os.ModeDir {
				if _, shouldSkip := skip[ent.Name()]; !shouldSkip {
					queue = append(queue, rel)
				}
			} else if linfo.Mode().IsRegular() && len(found) < MaxListedFiles {
				found = append(found, rel)
			}
		}
	}
	sort.Strings(found)
	if found == nil {
		return []string{}
	}
	return found
}

func truncateDiffText(text string, maxRunes int) (string, bool) {
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text, false
	}
	cut := string(runes[:maxRunes])
	if nl := strings.LastIndexByte(cut, '\n'); nl >= 0 && len([]rune(cut[:nl])) > maxRunes/2 {
		return cut[:nl+1], true
	}
	return cut, true
}

// Workspace provides read-only git change, diff, file list, and file preview views scoped to Cwd.
type Workspace struct {
	Cwd string

	mu          sync.Mutex
	cachedAt    time.Time
	cachedPaths []string
	inFlight    *inFlightListing
}

type inFlightListing struct {
	done  chan struct{}
	paths []string
	err   error
}

// NewWorkspace constructs a read-only Workspace rooted at cwd.
func NewWorkspace(cwd string) *Workspace {
	return &Workspace{Cwd: cwd}
}

func (w *Workspace) relative(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) {
		return "", &WorkspaceError{Code: WorkspaceErrInvalid, Message: "A path is required."}
	}
	target, err := tools.ResolveInside(w.Cwd, p)
	if err != nil {
		return "", &WorkspaceError{Code: WorkspaceErrInvalid, Message: "That path is outside the workspace."}
	}
	rootAbs, err := filepath.Abs(w.Cwd)
	if err != nil {
		return "", &WorkspaceError{Code: WorkspaceErrInvalid, Message: "That path is outside the workspace."}
	}
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil || rel == "" || rel == "." {
		return "", &WorkspaceError{Code: WorkspaceErrInvalid, Message: "A file path is required."}
	}
	return filepath.ToSlash(rel), nil
}

// Changes returns git status inside the workspace (never running repository fsmonitor hooks).
func (w *Workspace) Changes(ctx context.Context) (Changes, error) {
	prefix, inRepo, err := repoPrefix(ctx, w.Cwd)
	if errors.Is(err, errGitMissing) {
		return Changes{Git: false, Reason: "no-git", Files: []ChangedFile{}}, nil
	}
	if err != nil {
		return Changes{}, err
	}
	if !inRepo {
		reason := "no-git"
		if gitInstalled(ctx) {
			reason = "no-repo"
		}
		return Changes{Git: false, Reason: reason, Files: []ChangedFile{}}, nil
	}
	res, err := runGit(ctx, w.Cwd, []string{"status", "--porcelain=v1", "-z", "--branch", "--untracked-files=all", "--", "."})
	if err != nil {
		return Changes{}, err
	}
	return ParseStatus(res.stdout, prefix), nil
}

// Diff returns the unified diff for file (optionally with old rename path from).
func (w *Workspace) Diff(ctx context.Context, file, from string) (FileDiff, error) {
	target, err := w.relative(file)
	if err != nil {
		return FileDiff{}, err
	}
	paths := []string{target}
	if from != "" {
		fromRel, ferr := w.relative(from)
		if ferr != nil {
			return FileDiff{}, ferr
		}
		paths = []string{fromRel, target}
	}

	_, inRepo, rerr := repoPrefix(ctx, w.Cwd)
	if rerr != nil && !errors.Is(rerr, errGitMissing) {
		return FileDiff{}, rerr
	}
	if !inRepo {
		return FileDiff{}, &WorkspaceError{Code: WorkspaceErrNotFound, Message: "This workspace is not a git repository."}
	}

	headCheck, err := runGit(ctx, w.Cwd, []string{"rev-parse", "--verify", "-q", "HEAD"}, 0, 1)
	if err != nil {
		return FileDiff{}, err
	}
	baseRef := "--cached"
	if headCheck.code == 0 {
		baseRef = "HEAD"
	}

	args := append([]string{"diff"}, diffFlags...)
	args = append(args, baseRef, "--")
	args = append(args, paths...)
	out, err := runGit(ctx, w.Cwd, args)
	if err != nil {
		return FileDiff{}, err
	}

	if strings.TrimSpace(out.stdout) == "" {
		untracked, uerr := runGit(ctx, w.Cwd, []string{"ls-files", "--others", "--exclude-standard", "-z", "--", target})
		if uerr == nil && untracked.stdout != "" {
			noIdxArgs := append([]string{"diff"}, diffFlags...)
			noIdxArgs = append(noIdxArgs, "--no-index", "--", "/dev/null", target)
			if noIdxOut, nerr := runGit(ctx, w.Cwd, noIdxArgs, 0, 1); nerr == nil {
				out = noIdxOut
			}
		}
	}

	diffText, truncated := truncateDiffText(out.stdout, MaxDiffChars)
	return FileDiff{Path: target, Diff: diffText, Truncated: truncated}, nil
}

func (w *Workspace) allFiles(ctx context.Context) ([]string, error) {
	w.mu.Lock()
	if w.cachedPaths != nil && time.Since(w.cachedAt) < filesTTL {
		cached := w.cachedPaths
		w.mu.Unlock()
		return cached, nil
	}
	if w.inFlight != nil {
		fl := w.inFlight
		w.mu.Unlock()
		<-fl.done
		return fl.paths, fl.err
	}
	fl := &inFlightListing{done: make(chan struct{})}
	w.inFlight = fl
	w.mu.Unlock()

	paths, err := w.readListing(ctx)

	w.mu.Lock()
	if err == nil {
		w.cachedPaths = paths
		w.cachedAt = time.Now()
	}
	w.inFlight = nil
	fl.paths = paths
	fl.err = err
	close(fl.done)
	w.mu.Unlock()

	return paths, err
}

func (w *Workspace) readListing(ctx context.Context) ([]string, error) {
	var (
		wg      sync.WaitGroup
		listed  gitResult
		listErr error
		deleted gitResult
		delErr  error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		listed, listErr = runGit(ctx, w.Cwd, []string{"ls-files", "-z", "--cached", "--others", "--exclude-standard"}, 0, 128)
	}()
	go func() {
		defer wg.Done()
		deleted, delErr = runGit(ctx, w.Cwd, []string{"ls-files", "-z", "--deleted"}, 0, 128)
	}()
	wg.Wait()

	if listErr == nil && listed.code == 0 {
		gone := make(map[string]struct{})
		if delErr == nil && deleted.code == 0 {
			for _, p := range strings.Split(deleted.stdout, "\x00") {
				if p != "" {
					gone[p] = struct{}{}
				}
			}
		}
		seen := make(map[string]struct{})
		var files []string
		for _, p := range strings.Split(listed.stdout, "\x00") {
			if p == "" {
				continue
			}
			if _, isGone := gone[p]; isGone {
				continue
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			files = append(files, p)
		}
		sort.Strings(files)
		if len(files) > MaxListedFiles {
			files = files[:MaxListedFiles]
		}
		if files == nil {
			return []string{}, nil
		}
		return files, nil
	}
	if listErr != nil && !errors.Is(listErr, errGitMissing) {
		return nil, listErr
	}
	rootAbs, err := filepath.Abs(w.Cwd)
	if err != nil {
		rootAbs = filepath.Clean(w.Cwd)
	}
	return walkWorkspaceFiles(rootAbs), nil
}

// Files returns paths matching query ranked by closeness, clamped to [1, 200].
func (w *Workspace) Files(ctx context.Context, query string, limit int) (FileList, error) {
	all, err := w.allFiles(ctx)
	if err != nil {
		return FileList{}, err
	}
	clamped := max(1, min(limit, 200))
	return FileList{
		Files: RankPaths(all, query, clamped),
		Total: len(all),
	}, nil
}

// Preview safely reads up to MaxPreviewBytes of a regular file inside the workspace.
func (w *Workspace) Preview(_ context.Context, file string) (FilePreview, error) {
	rel, err := w.relative(file)
	if err != nil {
		return FilePreview{}, err
	}
	if rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return FilePreview{}, &WorkspaceError{Code: WorkspaceErrInvalid, Message: "Git's own files are not shown."}
	}

	rootAbs, err := filepath.Abs(w.Cwd)
	if err != nil {
		return FilePreview{}, &WorkspaceError{Code: WorkspaceErrInvalid, Message: "That path is outside the workspace."}
	}
	root, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return FilePreview{}, &WorkspaceError{Code: WorkspaceErrNotFound, Message: "No such file."}
	}
	joined := filepath.Join(root, filepath.FromSlash(rel))
	realTarget, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return FilePreview{}, &WorkspaceError{Code: WorkspaceErrNotFound, Message: "No such file."}
	}
	back, err := filepath.Rel(root, realTarget)
	if err != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) || filepath.IsAbs(back) {
		return FilePreview{}, &WorkspaceError{Code: WorkspaceErrInvalid, Message: "That path is outside the workspace."}
	}

	info, err := os.Lstat(realTarget)
	if err != nil {
		return FilePreview{}, &WorkspaceError{Code: WorkspaceErrNotFound, Message: "No such file."}
	}
	if !info.Mode().IsRegular() {
		return FilePreview{}, &WorkspaceError{Code: WorkspaceErrInvalid, Message: "That is not a file."}
	}

	f, err := os.Open(realTarget)
	if err != nil {
		return FilePreview{}, err
	}
	defer f.Close()

	toRead := min(info.Size(), int64(MaxPreviewBytes))
	buf := make([]byte, toRead)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return FilePreview{}, err
	}
	data := buf[:n]
	probe := data
	if len(probe) > 8000 {
		probe = probe[:8000]
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return FilePreview{
			Path:      rel,
			Content:   "",
			Binary:    true,
			Size:      info.Size(),
			Truncated: false,
		}, nil
	}
	return FilePreview{
		Path:      rel,
		Content:   string(data),
		Binary:    false,
		Size:      info.Size(),
		Truncated: info.Size() > int64(len(data)),
	}, nil
}
