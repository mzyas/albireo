package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// runAgainstStream serves chunks as one SSE response that then closes cleanly.
func runAgainstStream(t *testing.T, newProvider func(baseURL string) types.Provider, chunks ...string) (types.TurnResult, string, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("content-type", "text/event-stream")
		for _, chunk := range chunks {
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	var streamed strings.Builder
	res, err := newProvider(srv.URL).RunTurn(context.Background(), types.TurnRequest{
		Model:    "m",
		Messages: []types.Message{{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "hi"}}}},
	}, func(ev types.StreamEvent) { streamed.WriteString(ev.Text) })
	return res, streamed.String(), err
}

func anthropicAt(url string) types.Provider {
	return NewAnthropicProvider(AnthropicOptions{APIKey: "test-key", BaseURL: url})
}

func openAIAt(url string) types.Provider {
	return NewOpenAIProvider(OpenAIOptions{Auth: types.AuthModeNone, BaseURL: url})
}

func openAIResponsesAt(url string) types.Provider {
	return NewOpenAIResponsesProvider(OpenAIResponsesOptions{APIKey: "test-key", BaseURL: url})
}

func googleAt(url string) types.Provider {
	return NewGoogleProvider(GoogleOptions{APIKey: "test-key", BaseURL: url})
}

// A stream that closes before the protocol says the response is over is a cut-off answer, even when
// the connection ends cleanly. It must not be committed as a finished turn.
func TestStreamThatEndsEarlyIsAnError(t *testing.T) {
	anthropicStart := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half"}}`,
	}
	const (
		noMessageStop  = "without message_stop"
		noFinishReason = "without a finish_reason"
		noResponseEnd  = "without response.completed or response.incomplete"
		noGoogleFinish = "without a finishReason"
	)
	openAIHalf := `{"choices":[{"delta":{"content":"half"}}]}`
	responsesHalf := `{"type":"response.output_text.delta","delta":"half"}`
	googleHalf := `{"candidates":[{"content":{"parts":[{"text":"half"}]}}]}`
	cases := []struct {
		name        string
		newProvider func(string) types.Provider
		chunks      []string
		want        string
	}{
		{"anthropic mid-text", anthropicAt, anthropicStart, noMessageStop},
		{"anthropic before message_stop", anthropicAt, append(append([]string(nil), anthropicStart...),
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`), noMessageStop},
		{"openai completions", openAIAt, []string{openAIHalf}, noFinishReason},
		// The TS adapter's SDK consumes [DONE], so neither runtime lets it stand in for a finish_reason.
		{"openai completions [DONE] without finish_reason", openAIAt, []string{openAIHalf, `[DONE]`}, noFinishReason},
		{"openai responses", openAIResponsesAt, []string{responsesHalf}, noResponseEnd},
		{"openai responses completed without a response", openAIResponsesAt, []string{responsesHalf, `{"type":"response.completed"}`}, noResponseEnd},
		{"google", googleAt, []string{googleHalf}, noGoogleFinish},
		{"google candidate after a blocked prompt", googleAt, []string{`{"promptFeedback":{"blockReason":"SAFETY"}}`, googleHalf}, noGoogleFinish},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, streamed, err := runAgainstStream(t, tc.newProvider, tc.chunks...)
			if streamed != "half" {
				t.Fatalf("expected the partial text to stream first, got %q", streamed)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected an error saying %q, got err=%v stopReason=%q", tc.want, err, res.StopReason)
			}
		})
	}
}

// Endings that compatible servers do produce for a complete response must keep working.
func TestStreamEndingsThatAreComplete(t *testing.T) {
	cases := []struct {
		name        string
		newProvider func(string) types.Provider
		chunks      []string
	}{
		{"openai completions finish_reason without [DONE]", openAIAt, []string{`{"choices":[{"delta":{"content":"all"},"finish_reason":"stop"}]}`}},
		{"openai responses incomplete", openAIResponsesAt, []string{`{"type":"response.incomplete","response":{"status":"incomplete"}}`}},
		{"google blocked prompt", googleAt, []string{`{"promptFeedback":{"blockReason":"SAFETY"}}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := runAgainstStream(t, tc.newProvider, tc.chunks...); err != nil {
				t.Fatalf("expected a completed turn, got %v", err)
			}
		})
	}
}

// An abort can arrive while the last bytes of a response are being handled. It is still an abort,
// not a cut-off stream.
func TestAbortAtTheEndOfAStreamIsReportedAsAbort(t *testing.T) {
	cases := []struct {
		name        string
		newProvider func(string) types.Provider
		chunks      []string
	}{
		{"anthropic", anthropicAt, []string{
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half"}}`,
		}},
		{"openai completions", openAIAt, []string{`{"choices":[{"delta":{"content":"half"}}]}`}},
		{"openai responses", openAIResponsesAt, []string{`{"type":"response.output_text.delta","delta":"half"}`}},
		{"google", googleAt, []string{`{"candidates":[{"content":{"parts":[{"text":"half"}]}}]}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("content-type", "text/event-stream")
				// The last event has no blank line after it, so it is only dispatched once the body has ended.
				_, _ = io.WriteString(w, "data: "+strings.Join(tc.chunks, "\n\ndata: ")+"\n")
			}))
			defer srv.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, err := tc.newProvider(srv.URL).RunTurn(ctx, types.TurnRequest{
				Model:    "m",
				Messages: []types.Message{{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "hi"}}}},
			}, func(types.StreamEvent) { cancel() })
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		})
	}
}
