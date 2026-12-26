package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/toolargs"

	"github.com/anthropics/anthropic-sdk-go"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// assertTruncatedCall fails unless fc carries the malformed-arguments marker
// that names truncation / invalid JSON, and no real arguments.
func assertTruncatedCall(t *testing.T, fc *genai.FunctionCall) {
	t.Helper()
	if fc == nil {
		t.Fatal("expected a function call, got none")
	}
	msg, ok := toolargs.Error(fc.Args)
	if !ok {
		t.Fatalf("args = %v, want the malformed-arguments marker", fc.Args)
	}
	for _, want := range []string{"not valid JSON", "truncated", fc.Name} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not mention %q", msg, want)
		}
	}
	if len(fc.Args) != 1 {
		t.Errorf("args = %v, want only the marker", fc.Args)
	}
}

func firstCall(t *testing.T, resps []*model.LLMResponse) *genai.FunctionCall {
	t.Helper()
	for _, r := range resps {
		if r.Partial || r.Content == nil {
			continue
		}
		for _, p := range r.Content.Parts {
			if p.FunctionCall != nil {
				return p.FunctionCall
			}
		}
	}
	return nil
}

func collectAll(t *testing.T, llm model.LLM, stream bool) []*model.LLMResponse {
	t.Helper()
	req := &model.LLMRequest{Contents: []*genai.Content{{Role: "user", Parts: []*genai.Part{{Text: "go"}}}}}
	var out []*model.LLMResponse
	for resp, err := range llm.GenerateContent(context.Background(), req, stream) {
		if err != nil {
			t.Fatalf("GenerateContent: %v", err)
		}
		if resp != nil {
			out = append(out, resp)
		}
	}
	return out
}

func TestParseToolArgs(t *testing.T) {
	if got := parseToolArgs("x", ""); got != nil {
		t.Errorf("empty = %v, want nil", got)
	}
	if got := parseToolArgs("x", `{"a":1}`); got["a"] != float64(1) {
		t.Errorf("valid = %v", got)
	}
	assertTruncatedCall(t, &genai.FunctionCall{Name: "x", Args: parseToolArgs("x", `{"a":"unterminat`)})
}

func TestAnthropicStreamingTruncatedToolArgs(t *testing.T) {
	sse := `event: message_start
data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"write","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.go\",\"content\":\"package ma"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":9}}

event: message_stop
data: {"type":"message_stop"}

`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, sse)
	}))
	t.Cleanup(srv.Close)
	llm, err := NewAnthropic(context.Background(), "claude-sonnet-4-6", "sk-test", srv.URL, "none", nil)
	if err != nil {
		t.Fatal(err)
	}
	assertTruncatedCall(t, firstCall(t, collectAll(t, llm, true)))
}

func TestAnthropicBetaToolUseTruncatedArgs(t *testing.T) {
	// The beta path decodes a raw JSON input; a cut-off one must not vanish.
	p := antBetaToolUsePart(betaToolUseBlockForTest(t, `{"path":"a.go","content":"pack`))
	assertTruncatedCall(t, p.FunctionCall)
}

func TestOpenAICompletionsStreamingTruncatedToolArgs(t *testing.T) {
	srv := sseToolCallServer(t, []string{
		`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write","arguments":"{\"path\":\"a.go\",\"content\":\"pack"}}]},"index":0}],"object":"chat.completion.chunk"}`,
		`{"choices":[{"delta":{},"finish_reason":"length","index":0}],"object":"chat.completion.chunk"}`,
	})
	defer srv.Close()
	calls := collectFunctionCalls(t, srv)
	if len(calls) != 1 {
		t.Fatalf("got %d calls", len(calls))
	}
	assertTruncatedCall(t, calls[0])
}

func TestOpenAICompletionsNonStreamingTruncatedToolArgs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"write","arguments":"{\"path\":\"a.go\",\"content\":\"pack"}}]}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(srv.Close)
	llm, err := NewOpenAI(context.Background(), "gemini-3.8-flash", "sk-test", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertTruncatedCall(t, firstCall(t, collectAll(t, llm, false)))
}

func TestOpenAIResponsesStreamingTruncatedToolArgs(t *testing.T) {
	srv := streamSSE(t,
		`{"type":"response.created","response":{"id":"r","object":"response","created_at":1.0,"status":"in_progress","model":"gpt-5-codex","error":null,"incomplete_details":null,"output":[],"usage":null}}`,
		`{"type":"response.output_item.added","output_index":0,"sequence_number":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"write","arguments":"","status":"in_progress"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","sequence_number":2,"delta":"{\"path\":\"a.go\",\"content\":\"pack"}`,
		`{"type":"response.incomplete","sequence_number":3,"response":{"id":"r","object":"response","created_at":1.0,"status":"incomplete","model":"gpt-5-codex","error":null,"incomplete_details":{"reason":"max_output_tokens"},"output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
	)
	m := newTestResponsesModel(t, srv.URL)
	resps, errs := collectResponsesStream(t, m)
	if len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
	assertTruncatedCall(t, firstCall(t, resps))
}

func TestOpenAIResponsesNonStreamingTruncatedToolArgs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r","object":"response","created_at":1.0,"status":"incomplete","model":"gpt-5-codex","error":null,"incomplete_details":{"reason":"max_output_tokens"},"instructions":null,"metadata":{},"tool_choice":"auto","tools":[],"parallel_tool_calls":true,
"output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"write","arguments":"{\"path\":\"a.go\",\"content\":\"pack","status":"incomplete"}],
"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(srv.Close)
	m := newTestResponsesModel(t, srv.URL)
	assertTruncatedCall(t, firstCall(t, collectAll(t, m, false)))
}

func betaToolUseBlockForTest(t *testing.T, input string) anthropic.BetaContentBlockUnion {
	t.Helper()
	return anthropic.BetaContentBlockUnion{Type: "tool_use", ID: "toolu_1", Name: "write", Input: json.RawMessage(input)}
}
