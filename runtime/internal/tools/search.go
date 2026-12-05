package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxSearchFileBytes   = 1_000_000
	MaxSearchLineChars   = 200
	BinaryProbeBytes     = 8000
	DefaultSearchTimeout = 30 * time.Second
)

var (
	skipSearchDirs = map[string]struct{}{
		".git":         {},
		".hg":          {},
		".svn":         {},
		"node_modules": {},
	}
	jsScriptPropRe = regexp.MustCompile(`\\([pP])\{Script=([A-Za-z_]+)\}`)
)

// SearchOptions configures a deterministic multi-core RE2 file search.
type SearchOptions struct {
	Target     string
	Root       string
	Pattern    string
	IgnoreCase bool
	Include    string
	MaxMatches int
	Timeout    time.Duration // zero defaults to DefaultSearchTimeout
}

// SearchResult captures matched lines and scan statistics.
type SearchResult struct {
	Lines            []string
	FilesWithMatches int
	FilesSearched    int
	Skipped          int
	Truncated        bool
}

type searchCandidate struct {
	seq int
	abs string
	rel string
}

type fileSearchOutcome struct {
	seq      int
	searched bool
	skipped  bool
	lines    []string
}

func compileSearchPattern(pattern string, ignoreCase bool) (*regexp.Regexp, error) {
	normalized := jsScriptPropRe.ReplaceAllString(pattern, `\$1{$2}`)
	if ignoreCase {
		normalized = "(?i)" + normalized
	}
	re, err := regexp.Compile(normalized)
	if err != nil {
		return nil, fmt.Errorf("Invalid regular expression: %v", err)
	}
	return re, nil
}

func searchExcerpt(line string, matchStartByte int) string {
	runes := []rune(line)
	if len(runes) <= MaxSearchLineChars {
		return line
	}
	matchRune := utf8.RuneCountInString(line[:max(0, min(matchStartByte, len(line)))])
	start := max(0, min(matchRune-60, len(runes)-MaxSearchLineChars))
	end := start + MaxSearchLineChars
	prefix := ""
	suffix := ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(runes) {
		suffix = "…"
	}
	return prefix + string(runes[start:end]) + suffix
}

// RunSearch executes a bounded, cancellable, deterministic multi-core RE2 search across workspace files.
func RunSearch(ctx context.Context, opts SearchOptions) (SearchResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return SearchResult{}, errors.New("Search aborted.")
	}

	re, err := compileSearchPattern(opts.Pattern, opts.IgnoreCase)
	if err != nil {
		return SearchResult{}, err
	}

	var includeRE *regexp.Regexp
	includeSlash := strings.Contains(opts.Include, "/")
	if opts.Include != "" {
		includeRE, err = GlobToRegExp(opts.Include)
		if err != nil {
			return SearchResult{}, err
		}
	}

	rootAbs, err := filepath.Abs(opts.Root)
	if err != nil {
		rootAbs = filepath.Clean(opts.Root)
	}
	shown := func(abs string) string {
		rel, rerr := filepath.Rel(rootAbs, abs)
		if rerr != nil || rel == "" {
			return "."
		}
		s := filepath.ToSlash(rel)
		if s == "" {
			return "."
		}
		return s
	}

	targetInfo, err := os.Stat(opts.Target)
	if err != nil {
		return SearchResult{}, fmt.Errorf("path not found: %s", shown(opts.Target))
	}

	var candidates []searchCandidate
	if !targetInfo.IsDir() {
		linfo, lerr := os.Lstat(opts.Target)
		if lerr == nil && linfo.Mode().IsRegular() {
			candidates = append(candidates, searchCandidate{
				seq: 0,
				abs: opts.Target,
				rel: filepath.Base(opts.Target),
			})
		}
	} else {
		var walk func(dir, relPrefix string)
		walk = func(dir, relPrefix string) {
			if ctx != nil && ctx.Err() != nil {
				return
			}
			entries, rerr := os.ReadDir(dir)
			if rerr != nil {
				return
			}
			for _, ent := range entries {
				name := ent.Name()
				if ent.Type()&os.ModeSymlink != 0 {
					continue
				}
				full := filepath.Join(dir, name)
				linfo, lerr := os.Lstat(full)
				if lerr != nil {
					continue
				}
				relPath := name
				if relPrefix != "" {
					relPath = relPrefix + "/" + name
				}
				modeType := linfo.Mode() & os.ModeType
				if modeType == os.ModeDir {
					if _, skip := skipSearchDirs[name]; !skip {
						walk(full, relPath)
					}
					continue
				}
				if linfo.Mode().IsRegular() {
					if includeRE != nil && !MatchesGlob(includeRE, includeSlash, relPath) {
						continue
					}
					candidates = append(candidates, searchCandidate{
						seq: len(candidates),
						abs: full,
						rel: relPath,
					})
				}
			}
		}
		walk(opts.Target, "")
	}

	if ctx != nil && ctx.Err() != nil {
		return SearchResult{}, errors.New("Search aborted.")
	}
	if len(candidates) == 0 {
		return SearchResult{}, nil
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultSearchTimeout
	}
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	searchCtx, cancel := context.WithTimeout(baseCtx, timeout)
	defer cancel()

	maxMatches := opts.MaxMatches
	if maxMatches <= 0 {
		maxMatches = MaxGrepMatches
	}

	workers := min(max(1, runtime.GOMAXPROCS(0)), 8)
	if len(candidates) < workers {
		workers = len(candidates)
	}

	jobs := make(chan searchCandidate)
	outcomes := make(chan fileSearchOutcome, workers*2)

	for w := 0; w < workers; w++ {
		go func() {
			for cand := range jobs {
				if searchCtx.Err() != nil {
					return
				}
				outcomes <- scanSearchFile(searchCtx, cand, shown(cand.abs), re, maxMatches)
			}
		}()
	}

	go func() {
		defer close(jobs)
		for _, cand := range candidates {
			select {
			case jobs <- cand:
			case <-searchCtx.Done():
				return
			}
		}
	}()

	var res SearchResult
	pending := make(map[int]fileSearchOutcome)
	nextSeq := 0

	for nextSeq < len(candidates) {
		select {
		case <-searchCtx.Done():
			if ctx != nil && ctx.Err() != nil {
				return SearchResult{}, errors.New("Search aborted.")
			}
			return SearchResult{}, fmt.Errorf(
				"Search timed out after %.1fs; the pattern may be too expensive. Use a simpler pattern or a narrower path or include.",
				timeout.Seconds(),
			)
		case out := <-outcomes:
			pending[out.seq] = out
			for {
				ready, ok := pending[nextSeq]
				if !ok {
					break
				}
				delete(pending, nextSeq)
				nextSeq++

				if ready.skipped {
					res.Skipped++
					continue
				}
				if ready.searched {
					res.FilesSearched++
				}
				hit := false
				for _, matchLine := range ready.lines {
					if len(res.Lines) >= maxMatches {
						res.Truncated = true
						if hit {
							res.FilesWithMatches++
						}
						cancel()
						return res, nil
					}
					hit = true
					res.Lines = append(res.Lines, matchLine)
				}
				if hit {
					res.FilesWithMatches++
				}
			}
		}
	}

	return res, nil
}

func scanSearchFile(ctx context.Context, cand searchCandidate, shownPath string, re *regexp.Regexp, maxLines int) fileSearchOutcome {
	out := fileSearchOutcome{seq: cand.seq}
	info, err := os.Stat(cand.abs)
	if err != nil || info.Size() > MaxSearchFileBytes {
		out.skipped = true
		return out
	}
	buf, err := os.ReadFile(cand.abs)
	if err != nil {
		out.skipped = true
		return out
	}
	probe := buf
	if len(probe) > BinaryProbeBytes {
		probe = probe[:BinaryProbeBytes]
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		out.skipped = true
		return out
	}

	out.searched = true
	lines := strings.Split(string(buf), "\n")
	for i, rawLine := range lines {
		if ctx.Err() != nil {
			break
		}
		line := strings.TrimSuffix(rawLine, "\r")
		loc := re.FindStringIndex(line)
		if loc == nil {
			continue
		}
		out.lines = append(out.lines, fmt.Sprintf("%s:%d: %s", shownPath, i+1, searchExcerpt(line, loc[0])))
		if len(out.lines) > maxLines {
			// Retain at most maxLines+1 so coordinator reliably detects Truncated at exact boundary.
			break
		}
	}
	return out
}

// FormatSearchResult renders search output in the exact TS format consumed by the model.
func FormatSearchResult(r SearchResult, maxMatches int) string {
	skipped := ""
	if r.Skipped > 0 {
		skipped = fmt.Sprintf(" Skipped %d binary, oversized or unreadable files.", r.Skipped)
	}
	if len(r.Lines) == 0 {
		return fmt.Sprintf("No matches in %d files.%s", r.FilesSearched, skipped)
	}
	limit := ""
	if r.Truncated {
		limit = fmt.Sprintf(" Stopped at the limit of %d matches; narrow the pattern, path or include to see the rest.", maxMatches)
	}
	return fmt.Sprintf("%s\n\n%d matches in %d files.%s%s", strings.Join(r.Lines, "\n"), len(r.Lines), r.FilesWithMatches, limit, skipped)
}
