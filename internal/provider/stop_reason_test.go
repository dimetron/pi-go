package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/genai"
)

func TestAntFinishReason(t *testing.T) {
	tests := map[string]genai.FinishReason{
		"":                              genai.FinishReasonStop,
		"end_turn":                      genai.FinishReasonStop,
		"tool_use":                      genai.FinishReasonStop,
		"stop_sequence":                 genai.FinishReasonStop,
		"max_tokens":                    genai.FinishReasonMaxTokens,
		"refusal":                       genai.FinishReasonSafety,
		"pause_turn":                    genai.FinishReasonContinuation,
		"schema_enforcement_failed":     genai.FinishReasonMalformedResponse,
		"model_context_window_exceeded": genai.FinishReasonOther,
		"something_new":                 genai.FinishReasonStop,
	}
	for in, want := range tests {
		if got := antFinishReason(in); got != want {
			t.Errorf("antFinishReason(%q) = %s, want %s", in, got, want)
		}
	}
}

func antStopStream(stopReason, details string) string {
	return fmt.Sprintf(`event: message_start
data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":%q,"stop_sequence":null,"stop_details":%s},"usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`, stopReason, details)
}

func TestAnthropicStreamingStopReasons(t *testing.T) {
	tests := []struct {
		reason, details string
		finish          genai.FinishReason
		wantDetails     string
	}{
		{"refusal", `{"type":"refusal","category":"cyber","explanation":"blocked by policy"}`, genai.FinishReasonSafety, "cyber: blocked by policy"},
		{"pause_turn", `null`, genai.FinishReasonContinuation, ""},
		{"schema_enforcement_failed", `null`, genai.FinishReasonMalformedResponse, ""},
	}
	for _, tc := range tests {
		t.Run(tc.reason, func(t *testing.T) {
			sse := antStopStream(tc.reason, tc.details)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, sse)
			}))
			t.Cleanup(srv.Close)
			llm, err := NewAnthropic(context.Background(), "claude-sonnet-4-6", "sk-test", srv.URL, "none", nil)
			if err != nil {
				t.Fatal(err)
			}
			resps := collectAll(t, llm, true)
			final := resps[len(resps)-1]
			if final.FinishReason != tc.finish {
				t.Errorf("FinishReason = %s, want %s", final.FinishReason, tc.finish)
			}
			if got := final.CustomMetadata[MetaStopReason]; got != tc.reason {
				t.Errorf("%s = %v, want %s", MetaStopReason, got, tc.reason)
			}
			if got, _ := final.CustomMetadata[MetaStopDetails].(string); got != tc.wantDetails {
				t.Errorf("%s = %q, want %q", MetaStopDetails, got, tc.wantDetails)
			}
		})
	}
}

func TestAnthropicNonStreamingRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"m","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":"bio","explanation":"no"},"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)
	llm, err := NewAnthropic(context.Background(), "claude-sonnet-4-6", "sk-test", srv.URL, "none", nil)
	if err != nil {
		t.Fatal(err)
	}
	resps := collectAll(t, llm, false)
	final := resps[len(resps)-1]
	if final.FinishReason != genai.FinishReasonSafety || final.CustomMetadata[MetaStopDetails] != "bio: no" {
		t.Errorf("finish=%s meta=%v", final.FinishReason, final.CustomMetadata)
	}
}
