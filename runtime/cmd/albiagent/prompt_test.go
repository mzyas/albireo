package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPromptHeadlessContinueResumeAndTSInterop(t *testing.T) {
	var reqMu sync.Mutex
	var recordedRequests []map[string]any
	step := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)

		reqMu.Lock()
		step++
		curStep := step
		recordedRequests = append(recordedRequests, parsed)
		reqMu.Unlock()

		w.Header().Set("content-type", "text/event-stream")
		reply := fmt.Sprintf("reply-%d", curStep)
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n", reply)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	root := t.TempDir()
	cfgDir := filepath.Join(root, "config")
	workDir := filepath.Join(root, "work")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.MkdirAll(workDir, 0o700)

	providersJSON := fmt.Sprintf(`{
  "providers": {
    "mock": {
      "name": "Mock OpenAI",
      "api": "openai-completions",
      "baseURL": %q,
      "auth": "none",
      "defaultModel": "gpt-mock"
    }
  }
}
`, srv.URL+"/v1")
	if err := os.WriteFile(filepath.Join(cfgDir, "providers.json"), []byte(providersJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. First headless --prompt run creates and persists a session
	var out1, err1 bytes.Buffer
	args1, err := parseRootArgs([]string{"--provider", "mock", "--cwd", workDir, "--config-dir", cfgDir, "--prompt", "hello first"})
	if err != nil {
		t.Fatal(err)
	}
	code1 := RunPromptCommand(context.Background(), args1, PromptIO{
		Stdout:           &out1,
		Stderr:           &err1,
		WorkingDir:       workDir,
		ConfigDir:        cfgDir,
		DisableProtector: true,
	})
	if code1 != 0 || out1.String() != "reply-1\n" {
		t.Fatalf("run 1 failed: code=%d out=%q err=%q", code1, out1.String(), err1.String())
	}

	// Verify 1 session was saved
	sessFiles, err := os.ReadDir(filepath.Join(cfgDir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	var sessionID string
	for _, f := range sessFiles {
		if strings.HasSuffix(f.Name(), ".jsonl") {
			sessionID = strings.TrimSuffix(f.Name(), ".jsonl")
		}
	}
	if sessionID == "" {
		t.Fatalf("expected saved session .jsonl file")
	}

	// 2. --continue --prompt loads prior conversation and sends full history
	var out2, err2 bytes.Buffer
	args2, err := parseRootArgs([]string{"--continue", "--cwd", workDir, "--config-dir", cfgDir, "--prompt", "second turn"})
	if err != nil {
		t.Fatal(err)
	}
	code2 := RunPromptCommand(context.Background(), args2, PromptIO{
		Stdout:           &out2,
		Stderr:           &err2,
		WorkingDir:       workDir,
		ConfigDir:        cfgDir,
		DisableProtector: true,
	})
	if code2 != 0 || out2.String() != "reply-2\n" {
		t.Fatalf("run 2 failed: code=%d out=%q err=%q", code2, out2.String(), err2.String())
	}
	reqMu.Lock()
	msgs2 := recordedRequests[1]["messages"].([]any)
	reqMu.Unlock()
	// system + user1 + assistant1 + user2 = 4 messages
	if len(msgs2) != 4 {
		t.Fatalf("expected 4 messages on --continue, got %d (%+v)", len(msgs2), msgs2)
	}

	// 3. --resume <id> --no-save --prompt does not alter the saved session file
	jsonlPath := filepath.Join(cfgDir, "sessions", sessionID+".jsonl")
	beforeNoSave, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatal(err)
	}

	var out3, err3 bytes.Buffer
	args3, err := parseRootArgs([]string{"--resume", sessionID, "--no-save", "--cwd", workDir, "--config-dir", cfgDir, "--prompt", "ephemeral turn"})
	if err != nil {
		t.Fatal(err)
	}
	code3 := RunPromptCommand(context.Background(), args3, PromptIO{
		Stdout:           &out3,
		Stderr:           &err3,
		WorkingDir:       workDir,
		ConfigDir:        cfgDir,
		DisableProtector: true,
	})
	if code3 != 0 || out3.String() != "reply-3\n" {
		t.Fatalf("run 3 failed: code=%d out=%q err=%q", code3, out3.String(), err3.String())
	}
	afterNoSave, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeNoSave, afterNoSave) {
		t.Fatalf("expected --no-save not to modify %s", jsonlPath)
	}

	// 4. Verify saved session from Go --prompt loads cleanly in TS @albiagent/store
	storeDist := filepath.Join("..", "..", "..", "packages", "store", "dist", "index.js")
	if _, err := os.Stat(storeDist); err == nil {
		if _, err := exec.LookPath("node"); err == nil {
			script := fmt.Sprintf(`
import assert from "node:assert/strict";
import { SessionStore } from %q;
const ss = new SessionStore(%q);
const loaded = await ss.load(%q);
assert.equal(loaded.skipped, 0);
assert.equal(loaded.messages.length, 4);
assert.equal(loaded.meta.provider, "mock");
assert.equal(loaded.meta.model, "gpt-mock");
`, filepath.ToSlash(storeDist), filepath.ToSlash(filepath.Join(cfgDir, "sessions")), sessionID)
			cmd := exec.Command("node", "--input-type=module", "-e", script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("TS SessionStore failed to load Go-saved prompt session: %v\n%s", err, out)
			}
		}
	}
}

func TestPromptFlagValidation(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runMain([]string{"--continue", "--resume", "abc"}, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for --continue + --resume, got %d", code)
	}
	errBuf.Reset()
	if code := runMain([]string{"--prompt", "hi", "--tui"}, &out, &errBuf); code != 2 {
		t.Fatalf("expected exit 2 for --prompt + --tui, got %d", code)
	}
}

func TestPromptWithCodingToolsAndSkills(t *testing.T) {
	var mu sync.Mutex
	var reqCount int
	var firstReqSystem string
	var toolNames []string
	var lastToolResults []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)

		mu.Lock()
		reqCount++
		step := reqCount
		if step == 1 {
			if msgs, ok := parsed["messages"].([]any); ok {
				for _, mr := range msgs {
					if m, ok := mr.(map[string]any); ok && m["role"] == "system" {
						firstReqSystem, _ = m["content"].(string)
						break
					}
				}
			}
			if toolsRaw, ok := parsed["tools"].([]any); ok {
				for _, tr := range toolsRaw {
					if m, ok := tr.(map[string]any); ok {
						if fn, ok := m["function"].(map[string]any); ok {
							if n, _ := fn["name"].(string); n != "" {
								toolNames = append(toolNames, n)
							}
						}
					}
				}
			}
		} else if step == 4 {
			if msgs, ok := parsed["messages"].([]any); ok {
				for _, mr := range msgs {
					m, _ := mr.(map[string]any)
					if m["role"] == "tool" {
						lastToolResults = append(lastToolResults, fmt.Sprint(m["content"]))
					}
				}
			}
		}
		mu.Unlock()

		w.Header().Set("content-type", "text/event-stream")
		switch step {
		case 1:
			// Call grep and read_skill (both read-only, allowed without --yolo)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc1\",\"type\":\"function\",\"function\":{\"name\":\"grep\",\"arguments\":\"{\\\"pattern\\\":\\\"SECRET_MARKER\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		case 2:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc2\",\"type\":\"function\",\"function\":{\"name\":\"read_skill\",\"arguments\":\"{\\\"name\\\":\\\"guide\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		case 3:
			// Attempt edit_file -> without --yolo this asks approval and is denied headlessly
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc3\",\"type\":\"function\",\"function\":{\"name\":\"edit_file\",\"arguments\":\"{\\\"path\\\":\\\"note.txt\\\",\\\"old_string\\\":\\\"SECRET_MARKER\\\",\\\"new_string\\\":\\\"UPDATED\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	root := t.TempDir()
	cfgDir := filepath.Join(root, "config")
	workDir := filepath.Join(root, "work")
	skillDir := filepath.Join(workDir, ".albiagent", "skills", "guide")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(workDir, "note.txt"), []byte("line 1\nSECRET_MARKER\n"), 0o644)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\ndescription: Workspace guide\n---\nGUIDE_BODY_TEXT\n"), 0o644)

	providersJSON := fmt.Sprintf(`{"providers":{"mock":{"name":"Mock","api":"openai-completions","baseURL":%q,"auth":"none","defaultModel":"m1"}}}`, srv.URL+"/v1")
	_ = os.WriteFile(filepath.Join(cfgDir, "providers.json"), []byte(providersJSON), 0o600)

	// 1. Without --yolo: grep + read_skill succeed, edit_file is denied cleanly
	var out1, err1 bytes.Buffer
	args1, err := parseRootArgs([]string{"--provider", "mock", "--cwd", workDir, "--config-dir", cfgDir, "--prompt", "check workspace"})
	if err != nil {
		t.Fatal(err)
	}
	code1 := RunPromptCommand(context.Background(), args1, PromptIO{
		Stdout:           &out1,
		Stderr:           &err1,
		WorkingDir:       workDir,
		ConfigDir:        cfgDir,
		SkillsDir:        filepath.Join(root, "empty-skills"),
		McpConfigFile:    filepath.Join(root, "missing-mcp.json"),
		DisableProtector: true,
	})
	if code1 != 0 || out1.String() != "done\n" {
		t.Fatalf("unexpected non-yolo run: code=%d out=%q err=%q", code1, out1.String(), err1.String())
	}
	noteBytes, _ := os.ReadFile(filepath.Join(workDir, "note.txt"))
	if strings.Contains(string(noteBytes), "UPDATED") {
		t.Fatalf("edit_file must be denied in headless non-yolo mode")
	}

	mu.Lock()
	sys := firstReqSystem
	names := append([]string(nil), toolNames...)
	results := append([]string(nil), lastToolResults...)
	mu.Unlock()

	if !strings.Contains(sys, "Workspace guide") || strings.Contains(sys, "GUIDE_BODY_TEXT") {
		t.Fatalf("unexpected L0 skills prompt in CLI session: %s", sys)
	}
	if !strings.Contains(strings.Join(names, ","), "read_file") ||
		!strings.Contains(strings.Join(names, ","), "grep") ||
		!strings.Contains(strings.Join(names, ","), "spawn_subagent") ||
		!strings.Contains(strings.Join(names, ","), "read_skill") {
		t.Fatalf("missing default packs in CLI tools: %v", names)
	}
	if len(results) != 3 || !strings.Contains(results[0], "note.txt:2: SECRET_MARKER") || !strings.Contains(results[1], "GUIDE_BODY_TEXT") {
		t.Fatalf("unexpected grep/read_skill tool results: %+v", results)
	}

	// 2. With --yolo: edit_file executes and updates disk
	srvYolo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		msgs, _ := parsed["messages"].([]any)
		w.Header().Set("content-type", "text/event-stream")
		if len(msgs) <= 2 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc_e\",\"type\":\"function\",\"function\":{\"name\":\"edit_file\",\"arguments\":\"{\\\"path\\\":\\\"note.txt\\\",\\\"old_string\\\":\\\"SECRET_MARKER\\\",\\\"new_string\\\":\\\"UPDATED\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		} else {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"edited\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srvYolo.Close()

	cfgYolo := filepath.Join(root, "config-yolo")
	_ = os.MkdirAll(cfgYolo, 0o700)
	_ = os.WriteFile(filepath.Join(cfgYolo, "providers.json"), []byte(fmt.Sprintf(`{"providers":{"mock":{"name":"Mock","api":"openai-completions","baseURL":%q,"auth":"none","defaultModel":"m1"}}}`, srvYolo.URL+"/v1")), 0o600)

	var out2, err2 bytes.Buffer
	args2, _ := parseRootArgs([]string{"--provider", "mock", "--cwd", workDir, "--config-dir", cfgYolo, "--yolo", "--prompt", "edit workspace"})
	code2 := RunPromptCommand(context.Background(), args2, PromptIO{
		Stdout:           &out2,
		Stderr:           &err2,
		WorkingDir:       workDir,
		ConfigDir:        cfgYolo,
		DisableProtector: true,
	})
	if code2 != 0 || out2.String() != "edited\n" {
		t.Fatalf("unexpected yolo run: code=%d out=%q err=%q", code2, out2.String(), err2.String())
	}
	noteBytes2, _ := os.ReadFile(filepath.Join(workDir, "note.txt"))
	if !strings.Contains(string(noteBytes2), "UPDATED") {
		t.Fatalf("expected UPDATED in note.txt after --yolo edit, got %q", string(noteBytes2))
	}
}
