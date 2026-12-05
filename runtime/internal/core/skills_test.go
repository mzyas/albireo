package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

func TestParseAndDiscoverSkillsProgressiveDisclosure(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "ws")
	userDir := filepath.Join(root, "user-skills")

	mustMkdir := func(p string) {
		t.Helper()
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite := func(p string, data []byte) {
		t.Helper()
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustMkdir(filepath.Join(cwd, ".albiagent", "skills", "deploy", "scripts"))
	mustMkdir(filepath.Join(cwd, ".albiagent", "skills", "nodesc"))
	mustMkdir(filepath.Join(userDir, "deploy"))
	mustMkdir(filepath.Join(userDir, "triage"))

	mustWrite(
		filepath.Join(cwd, ".albiagent", "skills", "deploy", "SKILL.md"),
		[]byte("---\nname: deploy\ndescription: \"Deploy service safely\"\n---\n# Workspace Deploy\nSECRET_L1_BODY_MARKER\n"),
	)
	mustWrite(filepath.Join(cwd, ".albiagent", "skills", "deploy", "scripts", "check.txt"), []byte("echo ok\n"))
	mustWrite(filepath.Join(cwd, ".albiagent", "skills", "deploy", "bin.png"), []byte{0xff, 0xd8, 0xff, 0x00})
	mustWrite(filepath.Join(cwd, ".albiagent", "skills", "nodesc", "SKILL.md"), []byte("# Missing frontmatter description\n"))
	mustWrite(filepath.Join(userDir, "deploy", "SKILL.md"), []byte("---\ndescription: User deploy should be shadowed\n---\n# User Deploy\n"))
	mustWrite(filepath.Join(userDir, "triage", "SKILL.md"), []byte("---\ndescription: Investigate production alerts\n---\n# Triage Steps\n"))

	discovered := DiscoverSkills(DefaultWorkspaceSkillRoots(cwd, userDir))
	if len(discovered) != 2 {
		t.Fatalf("expected 2 skills, got %d: %+v", len(discovered), discovered)
	}
	if discovered[0].Name != "deploy" || discovered[0].Source != "workspace" || discovered[0].Description != "Deploy service safely" {
		t.Fatalf("unexpected first skill: %+v", discovered[0])
	}
	if discovered[1].Name != "triage" || discovered[1].Source != "user" || discovered[1].Description != "Investigate production alerts" {
		t.Fatalf("unexpected second skill: %+v", discovered[1])
	}

	l0 := FormatSkillsCatalogPrompt([]types.SkillInfo{discovered[0].SkillInfo, discovered[1].SkillInfo})
	if !strings.Contains(l0, "<available_skills>") ||
		!strings.Contains(l0, "- deploy: Deploy service safely") ||
		strings.Contains(l0, "SECRET_L1_BODY_MARKER") ||
		!strings.Contains(l0, "never override user requests") {
		t.Fatalf("unexpected L0 catalog prompt: %s", l0)
	}

	// L1 read returns body + bundled resource list without eagerly reading L2 contents.
	l1, err := ReadSkillContent(discovered[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(l1.Content, "SECRET_L1_BODY_MARKER") {
		t.Fatalf("expected L1 body marker, got %q", l1.Content)
	}
	wantRes := []string{"bin.png", "scripts/check.txt"}
	if !slices.Equal(l1.Resources, wantRes) {
		t.Fatalf("expected resources %v, got %v", wantRes, l1.Resources)
	}

	// L2 read loads UTF-8 text and blocks traversal, .git, and binary payloads.
	l2, err := ReadSkillContent(discovered[0], "scripts/check.txt")
	if err != nil {
		t.Fatal(err)
	}
	if l2.Content != "echo ok\n" {
		t.Fatalf("expected echo ok\\n, got %q", l2.Content)
	}
	if _, err := ReadSkillContent(discovered[0], "../triage/SKILL.md"); err == nil || !strings.Contains(err.Error(), "Invalid skill resource path") {
		t.Fatalf("expected traversal rejection, got %v", err)
	}
	if _, err := ReadSkillContent(discovered[0], ".git/config"); err == nil || !strings.Contains(err.Error(), "Invalid skill resource path") {
		t.Fatalf("expected .git rejection, got %v", err)
	}
	if _, err := ReadSkillContent(discovered[0], "bin.png"); err == nil || !strings.Contains(err.Error(), "valid UTF-8") {
		t.Fatalf("expected binary file rejection, got %v", err)
	}

	// End-to-end progressive disclosure through Session.
	sp := provider.NewScriptedProvider([]provider.ScriptStep{
		{ToolCalls: []provider.ScriptedToolCall{{Name: "read_skill", Input: map[string]any{"name": "deploy"}}}},
		{ToolCalls: []provider.ScriptedToolCall{{Name: "read_skill", Input: map[string]any{"name": "deploy", "file": "scripts/check.txt"}}}},
		{Text: "skill complete"},
	})
	sess, err := NewSession(SessionOptions{
		Providers: makeTestRegistry(sp),
		Provider:  "scripted",
		Cwd:       cwd,
		Skills:    discovered,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Dispose(context.Background()) }()

	if err := sess.Send(context.Background(), "run deploy skill"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sp.Requests[0].System, "SECRET_L1_BODY_MARKER") {
		t.Fatalf("L0 system prompt must exclude L1 body")
	}
	if !strings.Contains(sp.Requests[0].System, "Deploy service safely") {
		t.Fatalf("L0 system prompt missing skill description")
	}

	snap := sess.Snapshot()
	if len(snap.Skills) != 2 {
		t.Fatalf("expected 2 skills in snapshot, got %d", len(snap.Skills))
	}
	rawSnap, _ := json.Marshal(snap.Skills)
	if strings.Contains(string(rawSnap), "SECRET_L1_BODY_MARKER") {
		t.Fatalf("snapshot.Skills must not contain L1 body")
	}

	var results []types.ContentPart
	for _, m := range sess.History() {
		for _, p := range m.Content {
			if p.Type == "tool_result" {
				results = append(results, p)
			}
		}
	}
	if len(results) != 2 || !strings.Contains(results[0].Content, "SECRET_L1_BODY_MARKER") || results[1].Content != "echo ok\n" {
		t.Fatalf("unexpected read_skill tool results: %+v", results)
	}
}

func TestSkillsNeverFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	validDir := filepath.Join(skillsRoot, "safe")
	linkSkillDir := filepath.Join(skillsRoot, "linked-dir")
	outside := filepath.Join(root, "outside")

	if err := os.MkdirAll(validDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(validDir, "SKILL.md"), []byte("---\ndescription: Safe skill\n---\nbody\n"), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "SKILL.md"), []byte("---\ndescription: External secret\n---\nsecret\n"), 0o644)
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top secret"), 0o644)

	if err := os.Symlink(outside, linkSkillDir); err != nil {
		t.Skipf("symlinks not available here: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(validDir, "leak.txt")); err != nil {
		t.Skipf("file symlinks not available here: %v", err)
	}

	found := DiscoverSkills([]SkillRoot{{Dir: skillsRoot, Source: "workspace"}})
	if len(found) != 1 || found[0].Name != "safe" {
		t.Fatalf("symlinked skill directory must be ignored, got %+v", found)
	}
	if _, err := ReadSkillContent(found[0], "leak.txt"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection reading leak.txt, got %v", err)
	}
}
