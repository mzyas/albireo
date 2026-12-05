package runtime_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

func TestGoToTypeScriptInterop(t *testing.T) {
	verifyScript := filepath.Join("scripts", "verify-interop.mjs")
	vaultDist := filepath.Join("..", "packages", "vault", "dist", "index.js")
	storeDist := filepath.Join("..", "packages", "store", "dist", "index.js")
	if _, err := os.Stat(vaultDist); err != nil {
		t.Skip("packages/vault/dist not built; skipping Go->TS interop test")
	}
	if _, err := os.Stat(storeDist); err != nil {
		t.Skip("packages/store/dist not built; skipping Go->TS interop test")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not found; skipping Go->TS interop test")
	}

	ctx := context.Background()

	// Case 1: Passphrase vault + providers.json + v2 tree session (compaction + branch) + artifact
	dir1 := t.TempDir()
	pass := "go-to-ts-interop-pass"
	vsPass, err := vault.Open(ctx, vault.VaultStoreOptions{Dir: dir1, DisableProtector: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := vsPass.Initialize(ctx, &pass); err != nil {
		t.Fatal(err)
	}
	anthKey := "sk-ant-go-interop-fake-1234567890"
	if err := vsPass.UpdateProvider(ctx, "anthropic", vault.ProviderPatch{APIKey: &anthKey}); err != nil {
		t.Fatal(err)
	}
	if err := vsPass.SetServiceSecret(ctx, "mcp:github", "token", "ghp-go-interop-token-1234"); err != nil {
		t.Fatal(err)
	}
	vsPass.Lock()

	cfg1 := vault.OpenProviderConfig(vault.ProviderConfigStoreOptions{Dir: dir1})
	if _, err := cfg1.Upsert("custom-go", map[string]any{
		"name":         "Go Custom",
		"api":          "openai-responses",
		"baseURL":      "https://go-interop.example.com/v1?version=v1&api-version=2026-06",
		"defaultModel": "gpt-5",
		"headers":      map[string]any{"x-custom": "ok", "x-suppress": nil},
	}, nil); err != nil {
		t.Fatal(err)
	}

	workDir := filepath.Join(dir1, "work")
	_ = os.MkdirAll(workDir, 0o700)

	artifacts := store.NewFileArtifactStore(filepath.Join(dir1, "artifacts"))
	artMeta, err := artifacts.Put(ctx, types.ArtifactPutInput{
		Data:     []byte("Hello from Go → TS interop 测试\nLine 2\n"),
		MimeType: "text/plain",
		Summary:  "Go->TS artifact",
	})
	if err != nil {
		t.Fatal(err)
	}

	ss := store.NewSessionStore(filepath.Join(dir1, "sessions"))
	rec := ss.Record("anthropic", "claude-opus-5-5", workDir, store.RecordingOptions{})

	n1 := "n1"
	n2 := "n2"
	c1 := "c1"
	k1 := "k1"
	n3 := "n3"
	n4 := "n4"
	n5 := "n5"

	rec.RecordEvent(types.HistoryEvent{
		Type: types.HistoryEventMessage,
		Node: &types.HistoryNode{ID: n1, ParentID: nil, At: 1000, Message: types.Message{ID: n1, Role: "user", Content: []types.ContentPart{{Type: "text", Text: "first & <start>"}}}},
	})
	rec.RecordEvent(types.HistoryEvent{
		Type: types.HistoryEventMessage,
		Node: &types.HistoryNode{ID: n2, ParentID: &n1, At: 2000, Message: types.Message{ID: n2, Role: "assistant", Content: []types.ContentPart{{Type: "text", Text: "reply"}}}},
	})
	rec.RecordEvent(types.HistoryEvent{
		Type:    types.HistoryEventCompaction,
		Summary: "Compacted",
		Node:    &types.HistoryNode{ID: c1, ParentID: nil, At: 3000, ResetBranch: true, Message: types.Message{ID: c1, Role: "user", Kind: "compaction", Content: []types.ContentPart{{Type: "text", Text: "Compacted"}}}},
		Kept:    []types.HistoryNode{{ID: k1, ParentID: &c1, At: 3100, Message: types.Message{ID: k1, Role: "user", Content: []types.ContentPart{{Type: "text", Text: "kept"}}}}},
	})
	rec.RecordEvent(types.HistoryEvent{
		Type: types.HistoryEventMessage,
		Node: &types.HistoryNode{ID: n3, ParentID: &k1, At: 4000, Message: types.Message{ID: n3, Role: "assistant", Content: []types.ContentPart{{Type: "text", Text: "alt"}}}},
	})
	rec.RecordEvent(types.HistoryEvent{
		Type:     types.HistoryEventBranch,
		At:       5000,
		TargetID: &k1,
	}, 2)
	rec.RecordEvent(types.HistoryEvent{
		Type: types.HistoryEventMessage,
		Node: &types.HistoryNode{ID: n4, ParentID: &k1, At: 6000, Message: types.Message{
			ID:      n4,
			Role:    "user",
			Content: []types.ContentPart{{Type: "tool_result", CallID: "c1", Content: "ok", Parts: []types.ToolResultPart{{Type: "artifact_ref", ID: artMeta.ID, MimeType: "text/plain", Summary: artMeta.Summary, Bytes: &artMeta.Bytes}}}},
		}},
	})
	rec.RecordEvent(types.HistoryEvent{
		Type: types.HistoryEventMessage,
		Node: &types.HistoryNode{ID: n5, ParentID: &n4, At: 7000, Message: types.Message{
			ID:      n5,
			Role:    "assistant",
			Content: []types.ContentPart{{Type: "text", Text: "go branch final"}},
			Native: &types.NativePayload{
				Provider: "anthropic",
				Model:    "claude-opus-5-5",
				API:      "anthropic-messages",
				Payload:  json.RawMessage(`{"blocks":[{"type":"text","text":"go branch final"}]}`),
			},
		}},
	})
	rec.Stop()

	cmd1 := exec.Command(
		"node", verifyScript,
		"--dir", dir1,
		"--mode", "passphrase",
		"--passphrase", pass,
		"--session-id", rec.ID,
		"--artifact-id", artMeta.ID,
	)
	if out, err := cmd1.CombinedOutput(); err != nil {
		t.Fatalf("TS verification of Go passphrase/store output failed: %v\n%s", err, out)
	} else if !strings.Contains(string(out), "interop-ok") {
		t.Fatalf("unexpected output: %s", out)
	}

	// Case 2: OS-keychain mode vault created by Go -> opened by TS
	dir2 := t.TempDir()
	prot := vault.NewMemoryKeyProtector(true)
	vsKC, err := vault.Open(ctx, vault.VaultStoreOptions{Dir: dir2, Protector: prot})
	if err != nil {
		t.Fatal(err)
	}
	if err := vsKC.Initialize(ctx, nil); err != nil {
		t.Fatal(err)
	}
	oaiKey := "sk-proj-go-keychain-fake-1234567890"
	if err := vsKC.UpdateProvider(ctx, "openai", vault.ProviderPatch{APIKey: &oaiKey}); err != nil {
		t.Fatal(err)
	}
	masterKey, err := prot.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg2 := vault.OpenProviderConfig(vault.ProviderConfigStoreOptions{Dir: dir2})
	if _, err := cfg2.Upsert("custom-go", map[string]any{
		"api":          "openai-completions",
		"baseURL":      "https://go-kc.example.com/v1",
		"defaultModel": "gpt-5",
		"headers":      map[string]any{"x-suppress": nil},
	}, nil); err != nil {
		t.Fatal(err)
	}

	cmd2 := exec.Command(
		"node", verifyScript,
		"--dir", dir2,
		"--mode", "keychain",
		"--master-b64", base64.StdEncoding.EncodeToString(masterKey),
	)
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("TS verification of Go keychain output failed: %v\n%s", err, out)
	} else if !strings.Contains(string(out), "interop-ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
