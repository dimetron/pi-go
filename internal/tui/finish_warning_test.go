package tui

import (
	"strings"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/provider"
)

func finishEvent(reason genai.FinishReason, partial bool, md map[string]any) *session.Event {
	return &session.Event{LLMResponse: adkmodel.LLMResponse{FinishReason: reason, Partial: partial, CustomMetadata: md}}
}

func TestFinishWarning(t *testing.T) {
	tests := []struct {
		name string
		ev   *session.Event
		want string // substring; "" means no warning
	}{
		{"normal stop", finishEvent(genai.FinishReasonStop, false, nil), ""},
		{"max tokens has its own warning", finishEvent(genai.FinishReasonMaxTokens, false, nil), ""},
		{"partial ignored", finishEvent(genai.FinishReasonSafety, true, nil), ""},
		{"refusal with details", finishEvent(genai.FinishReasonSafety, false, map[string]any{
			provider.MetaStopReason: "refusal", provider.MetaStopDetails: "cyber: not allowed"}), "refused this request. cyber: not allowed"},
		{"pause_turn", finishEvent(genai.FinishReasonContinuation, false, map[string]any{provider.MetaStopReason: "pause_turn"}), "pause_turn"},
		{"schema failure", finishEvent(genai.FinishReasonMalformedResponse, false, map[string]any{provider.MetaStopReason: "schema_enforcement_failed"}), "schema_enforcement_failed"},
		{"unknown reason", finishEvent(genai.FinishReasonOther, false, map[string]any{provider.MetaStopReason: "weird"}), "unrecognized reason: weird"},
		{"other without metadata", finishEvent(genai.FinishReasonOther, false, nil), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := finishWarning(tc.ev)
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Errorf("finishWarning = %q, want it to contain %q", got, tc.want)
			}
		})
	}
	if finishWarning(nil) != "" {
		t.Error("nil event must yield no warning")
	}
}
