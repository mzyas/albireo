package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

type compatMatrixFixture struct {
	History           []types.Message `json:"history"`
	AnthropicNative   json.RawMessage `json:"anthropicNative"`
	AnthropicRebuilt  json.RawMessage `json:"anthropicRebuilt"`
	OpenAICompletions json.RawMessage `json:"openaiCompletions"`
	OpenAIResponses   json.RawMessage `json:"openaiResponses"`
	Google            json.RawMessage `json:"google"`
}

func assertJSONEqual(t *testing.T, label string, gotBytes, wantBytes []byte) {
	t.Helper()
	var gotAny, wantAny any
	if err := json.Unmarshal(gotBytes, &gotAny); err != nil {
		t.Fatalf("%s: unmarshal got failed: %v\ngot=%s", label, err, gotBytes)
	}
	if err := json.Unmarshal(wantBytes, &wantAny); err != nil {
		t.Fatalf("%s: unmarshal want failed: %v\nwant=%s", label, err, wantBytes)
	}
	if !reflect.DeepEqual(gotAny, wantAny) {
		gotPretty, _ := json.MarshalIndent(gotAny, "", "  ")
		wantPretty, _ := json.MarshalIndent(wantAny, "", "  ")
		t.Fatalf("%s mismatch against TS compat-matrix golden fixture:\nGOT:\n%s\nWANT:\n%s", label, gotPretty, wantPretty)
	}
}

func TestCompatMatrixAgainstTSGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "compat-matrix.json"))
	if err != nil {
		t.Fatalf("read compat-matrix.json: %v", err)
	}
	var fx compatMatrixFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("parse compat-matrix.json: %v", err)
	}

	gotAnthNative, err := fsutil.MarshalJSONNoEscape(ToAnthropicMessages(fx.History, "claude-x", "anthropic"))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, "anthropicNative", gotAnthNative, fx.AnthropicNative)

	gotAnthRebuilt, err := fsutil.MarshalJSONNoEscape(ToAnthropicMessages(fx.History, "claude-other", "anthropic"))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, "anthropicRebuilt", gotAnthRebuilt, fx.AnthropicRebuilt)

	gotChat, err := fsutil.MarshalJSONNoEscape(ToOpenAIMessages("SYS", fx.History, "gpt-x", ToOpenAIMessagesOptions{Provider: "openai"}))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, "openaiCompletions", gotChat, fx.OpenAICompletions)

	gotResponses, err := fsutil.MarshalJSONNoEscape(ToOpenAIResponsesInput(fx.History, "gpt-5", "openai-responses"))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, "openaiResponses", gotResponses, fx.OpenAIResponses)

	gotGoogle, err := fsutil.MarshalJSONNoEscape(ToGoogleContents(fx.History, "gemini-x", "google"))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, "google", gotGoogle, fx.Google)
}
