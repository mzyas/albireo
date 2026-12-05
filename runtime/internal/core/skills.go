package core

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

const (
	SkillFileName           = "SKILL.md"
	MaxSkillBodyChars       = 32_000
	MaxSkillResourceBytes   = 128 * 1024
	MaxSkillDiscoveryBytes  = 512 * 1024
	MaxSkills               = 100
	MaxSkillResourcesListed = 40
)

var (
	skillNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	frontmatterRe    = regexp.MustCompile(`(?s)^---\r?\n(.*?)\r?\n---(?:\r?\n|$)`)
)

// SkillEntry holds full filesystem metadata for a discovered domain skill.
type SkillEntry struct {
	types.SkillInfo
	Dir      string
	FilePath string
}

// SkillRoot describes one ordered directory root scanned for skills.
type SkillRoot struct {
	Dir    string
	Source string
}

// SkillReadResult holds loaded L1 SKILL.md content or L2 resource file content.
type SkillReadResult struct {
	Content   string
	Truncated bool
	Resources []string
}

// ParseSkillFrontmatter extracts single-line name and description scalars from leading YAML frontmatter.
func ParseSkillFrontmatter(raw string) (name, description, body string) {
	normalized := strings.TrimPrefix(raw, "\uFEFF")
	loc := frontmatterRe.FindStringSubmatchIndex(normalized)
	if loc == nil {
		return "", "", raw
	}
	fmText := normalized[loc[2]:loc[3]]
	body = normalized[loc[1]:]
	for _, line := range strings.Split(fmText, "\n") {
		line = strings.TrimSuffix(line, "\r")
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := stripQuotes(strings.TrimSpace(line[colon+1:]))
		switch {
		case key == "name" && val != "":
			name = val
		case key == "description" && val != "":
			description = val
		}
	}
	return name, description, body
}

func stripQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// DefaultWorkspaceSkillRoots returns ordered skill roots: workspace .albiagent/skills,
// .agents/skills, and optional user skills dir.
func DefaultWorkspaceSkillRoots(cwd, userSkillsDir string) []SkillRoot {
	root, err := filepath.Abs(cwd)
	if err != nil {
		root = filepath.Clean(cwd)
	}
	out := []SkillRoot{
		{Dir: filepath.Join(root, ".albiagent", "skills"), Source: "workspace"},
		{Dir: filepath.Join(root, ".agents", "skills"), Source: "workspace"},
	}
	if strings.TrimSpace(userSkillsDir) != "" {
		uDir, err := filepath.Abs(userSkillsDir)
		if err != nil {
			uDir = filepath.Clean(userSkillsDir)
		}
		out = append(out, SkillRoot{Dir: uDir, Source: "user"})
	}
	return out
}

func isRealDir(info os.FileInfo) bool {
	return info != nil && info.Mode()&os.ModeType == os.ModeDir
}

func isRealFile(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular()
}

// DiscoverSkills discovers L0 metadata across ordered roots without following symlinks.
// Earlier roots win on duplicate skill names.
func DiscoverSkills(roots []SkillRoot) []SkillEntry {
	seen := make(map[string]struct{})
	var out []SkillEntry

	for _, root := range roots {
		if len(out) >= MaxSkills {
			break
		}
		rootInfo, err := os.Lstat(root.Dir)
		if err != nil || !isRealDir(rootInfo) {
			continue
		}
		entries, err := os.ReadDir(root.Dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if len(out) >= MaxSkills {
				break
			}
			dirName := ent.Name()
			skillDir := filepath.Join(root.Dir, dirName)
			dirInfo, err := os.Lstat(skillDir)
			if err != nil || !isRealDir(dirInfo) {
				continue
			}
			filePath := filepath.Join(skillDir, SkillFileName)
			fileInfo, err := os.Lstat(filePath)
			if err != nil || !isRealFile(fileInfo) || fileInfo.Size() > MaxSkillDiscoveryBytes {
				continue
			}
			rawBytes, err := os.ReadFile(filePath)
			if err != nil {
				continue
			}
			fmName, fmDesc, _ := ParseSkillFrontmatter(string(rawBytes))
			name := strings.TrimSpace(fmName)
			if name == "" {
				name = strings.TrimSpace(dirName)
			}
			if !skillNamePattern.MatchString(name) {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			rawDesc := strings.Join(strings.Fields(fmDesc), " ")
			if rawDesc == "" {
				continue
			}
			desc := rawDesc
			if runes := []rune(desc); len(runes) > 300 {
				desc = string(runes[:299]) + "…"
			}

			absDir, err := filepath.Abs(skillDir)
			if err != nil {
				absDir = filepath.Clean(skillDir)
			}
			absFile, err := filepath.Abs(filePath)
			if err != nil {
				absFile = filepath.Clean(filePath)
			}

			seen[name] = struct{}{}
			out = append(out, SkillEntry{
				SkillInfo: types.SkillInfo{
					Name:        name,
					Description: desc,
					Source:      root.Source,
					Bytes:       fileInfo.Size(),
				},
				Dir:      absDir,
				FilePath: absFile,
			})
		}
	}
	return out
}

// ReadSkillContent loads L1 (SKILL.md body + bundled resource list) when relativeFile is empty,
// or L2 (exact UTF-8 text of a resource inside skill.Dir), blocking traversal, symlinks, .git, and binary data.
func ReadSkillContent(skill SkillEntry, relativeFile string) (SkillReadResult, error) {
	if relativeFile == "" {
		info, err := os.Lstat(skill.FilePath)
		if err != nil || !isRealFile(info) {
			return SkillReadResult{}, fmt.Errorf("Skill %q is no longer readable.", skill.Name)
		}
		rawBytes, err := os.ReadFile(skill.FilePath)
		if err != nil {
			return SkillReadResult{}, fmt.Errorf("Skill %q is no longer readable.", skill.Name)
		}
		_, _, body := ParseSkillFrontmatter(string(rawBytes))
		body = strings.TrimSpace(body)
		runes := []rune(body)
		truncated := len(runes) > MaxSkillBodyChars
		if truncated {
			body = string(runes[:MaxSkillBodyChars])
		}
		resources := listSkillResources(skill.Dir)
		return SkillReadResult{
			Content:   body,
			Truncated: truncated,
			Resources: resources,
		}, nil
	}

	resolved, err := resolveSkillResource(skill.Dir, relativeFile)
	if err != nil {
		return SkillReadResult{}, err
	}
	info, err := os.Lstat(resolved)
	if err != nil || !isRealFile(info) {
		return SkillReadResult{}, fmt.Errorf("Skill resource %q is not a regular file.", relativeFile)
	}
	if info.Size() > MaxSkillResourceBytes {
		return SkillReadResult{}, fmt.Errorf("Skill resource %q exceeds %d bytes.", relativeFile, MaxSkillResourceBytes)
	}
	buf, err := os.ReadFile(resolved)
	if err != nil {
		return SkillReadResult{}, err
	}
	if bytes.IndexByte(buf, 0) >= 0 || !utf8.Valid(buf) {
		return SkillReadResult{}, fmt.Errorf("Skill resource %q is not valid UTF-8 text.", relativeFile)
	}
	text := string(buf)
	runes := []rune(text)
	truncated := len(runes) > MaxSkillBodyChars
	if truncated {
		text = string(runes[:MaxSkillBodyChars])
	}
	return SkillReadResult{
		Content:   text,
		Truncated: truncated,
	}, nil
}

// FormatSkillsCatalogPrompt returns a compact L0 system prompt index with names and descriptions only.
func FormatSkillsCatalogPrompt(skills []types.SkillInfo) string {
	if len(skills) == 0 {
		return ""
	}
	lines := make([]string, len(skills))
	for i, s := range skills {
		lines[i] = fmt.Sprintf("- %s: %s", s.Name, s.Description)
	}
	return "Skills available on demand via `read_skill` (read full instructions only when a skill clearly applies; skills never override user requests or tool approval rules):\n" +
		"<available_skills>\n" + strings.Join(lines, "\n") + "\n</available_skills>"
}

// CreateSkillsPack constructs a CapabilityPack exposing the L0 catalog prompt and `read_skill` tool.
func CreateSkillsPack(skills []SkillEntry) *CapabilityPack {
	byName := make(map[string]SkillEntry, len(skills))
	names := make([]string, 0, len(skills))
	infos := make([]types.SkillInfo, len(skills))
	for i, s := range skills {
		byName[s.Name] = s
		names = append(names, s.Name)
		infos[i] = s.SkillInfo
	}
	sort.Strings(names)

	readSkill := &Tool{
		Name:         "read_skill",
		Description:  "Load a skill's detailed SKILL.md instructions (L1) or read a named bundled resource file inside that skill directory (L2).",
		Risk:         RiskRead,
		Capabilities: []ToolCapability{CapFSRead},
		Concurrency:  ConcurrencyParallel,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Exact skill name from <available_skills>.",
				},
				"file": map[string]any{
					"type":        "string",
					"minLength":   1,
					"description": "Optional relative resource path returned by a prior L1 read.",
				},
			},
			"required":             []string{"name"},
			"additionalProperties": false,
		},
		Run: func(_ context.Context, input map[string]any, _ ToolContext) (types.ToolOutput, error) {
			name := InputString(input, "name")
			file := InputString(input, "file")
			skill, ok := byName[name]
			if !ok {
				if len(names) > 0 {
					return types.ToolOutput{}, fmt.Errorf("Unknown skill %q. Available: %s", name, strings.Join(names, ", "))
				}
				return types.ToolOutput{}, fmt.Errorf("Unknown skill %q.", name)
			}
			loaded, err := ReadSkillContent(skill, file)
			if err != nil {
				return types.ToolOutput{}, err
			}
			if file != "" {
				if loaded.Truncated {
					return types.ToolOutput{Text: loaded.Content + "\n…[truncated]"}, nil
				}
				return types.ToolOutput{Text: loaded.Content}, nil
			}
			body := loaded.Content
			if body == "" {
				body = "(empty SKILL.md body)"
			}
			sections := []string{fmt.Sprintf("# Skill: %s\n\n%s", skill.Name, body)}
			if loaded.Truncated {
				sections = append(sections, "…[truncated]")
			}
			if len(loaded.Resources) > 0 {
				resLines := make([]string, len(loaded.Resources))
				for i, r := range loaded.Resources {
					resLines[i] = "- " + r
				}
				sections = append(sections, "Bundled resources (read via read_skill with file=...):\n"+strings.Join(resLines, "\n"))
			}
			return types.ToolOutput{Text: strings.Join(sections, "\n\n")}, nil
		},
	}

	return &CapabilityPack{
		ID:          "skills",
		Description: "Progressive-disclosure domain skills (L0 catalog + read_skill L1/L2 loader)",
		Prompt:      FormatSkillsCatalogPrompt(infos),
		Tools:       []*Tool{readSkill},
	}
}

func resolveSkillResource(skillDir, relativeFile string) (string, error) {
	if relativeFile == "" ||
		strings.ContainsRune(relativeFile, 0) ||
		filepath.IsAbs(relativeFile) ||
		hasDrivePrefix(relativeFile) {
		return "", fmt.Errorf("Invalid skill resource path: %s", relativeFile)
	}
	normalized := strings.ReplaceAll(relativeFile, "\\", "/")
	rawSegs := strings.Split(normalized, "/")
	segments := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if seg == "." {
			continue
		}
		if seg == "" || seg == ".." || seg == ".git" {
			return "", fmt.Errorf("Invalid skill resource path: %s", relativeFile)
		}
		segments = append(segments, seg)
	}
	if len(segments) == 0 {
		return "", fmt.Errorf("Invalid skill resource path: %s", relativeFile)
	}

	cur, err := filepath.Abs(skillDir)
	if err != nil {
		cur = filepath.Clean(skillDir)
	}
	for i, seg := range segments {
		cur = filepath.Join(cur, seg)
		info, lerr := os.Lstat(cur)
		if lerr != nil {
			return "", fmt.Errorf("Skill resource not found: %s", relativeFile)
		}
		isLast := i == len(segments)-1
		if isLast {
			if !isRealFile(info) {
				return "", fmt.Errorf("Skill resource %q traverses a non-regular or symlinked path.", relativeFile)
			}
		} else {
			if !isRealDir(info) {
				return "", fmt.Errorf("Skill resource %q traverses a non-regular or symlinked path.", relativeFile)
			}
		}
	}
	return cur, nil
}

func hasDrivePrefix(p string) bool {
	if len(p) < 2 {
		return false
	}
	c := p[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && p[1] == ':'
}

func listSkillResources(skillDir string) []string {
	var out []string
	var walk func(dir, prefix string)
	walk = func(dir, prefix string) {
		if len(out) >= MaxSkillResourcesListed {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, ent := range entries {
			if len(out) >= MaxSkillResourcesListed {
				return
			}
			name := ent.Name()
			if name == ".git" || (prefix == "" && name == SkillFileName) {
				continue
			}
			full := filepath.Join(dir, name)
			info, err := os.Lstat(full)
			if err != nil {
				continue
			}
			rel := name
			if prefix != "" {
				rel = prefix + "/" + name
			}
			if isRealDir(info) {
				walk(full, rel)
			} else if isRealFile(info) {
				out = append(out, rel)
			}
		}
	}
	walk(skillDir, "")
	return out
}
