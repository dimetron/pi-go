package provider

import (
	"testing"

	"google.golang.org/adk/v2/model"
)

// capReportingLLM reports a non-zero Capabilities so a wrapper test can tell
// "forwarded the inner model's answer" from "returned the zero value".
type capReportingLLM struct {
	model.LLM
	caps model.Capabilities
}

func (c capReportingLLM) Name() string                     { return "cap-reporting" }
func (c capReportingLLM) Capabilities() model.Capabilities { return c.caps }

// TestModelCapabilities pins what each pi-go LLM type answers when ADK asks
// whether it accepts a native output schema alongside tools.
//
// The answer matters only when an agent sets an OutputSchema, and pi-go sets
// none today — which is exactly why it needs pinning: nothing else fails if a
// wrapper starts answering for the model it wraps, or if a transport claims a
// capability its request builder does not implement.
//
// The rule is: a wrapper forwards, because it changes nothing about the
// request shape; a transport reports the zero value, because every one of them
// builds its request from req.Contents and req.Config.Tools and never reads
// ResponseSchema, so a native schema sent alongside tools would be dropped.
func TestModelCapabilities(t *testing.T) {
	// A non-zero inner answer, so a forwarding wrapper that answered from a
	// zero value of its own would fail rather than coincidentally match.
	inner := capReportingLLM{caps: model.Capabilities{AcceptsOutputSchemaAndTools: true}}

	t.Run("wrappers forward the inner model's answer", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			llm  model.LLM
		}{
			{"geminiRetryModel", geminiRetryModel{inner: inner}},
			{"gatewayGeminiWireName", gatewayGeminiWireName{inner: inner, modelName: "gemini-4-neon"}},
		} {
			if got := tt.llm.Capabilities(); got != inner.Capabilities() {
				t.Errorf("%s.Capabilities() = %+v, want the inner model's %+v",
					tt.name, got, inner.Capabilities())
			}
		}
	})

	t.Run("transports report the zero value", func(t *testing.T) {
		// Built without credentials on purpose: Capabilities must answer from
		// the type, not from a live client, since ADK calls it on every request
		// that carries an output schema.
		for _, tt := range []struct {
			name string
			llm  model.LLM
		}{
			{"anthropicModel", &anthropicModel{}},
			{"mistralModel", &mistralModel{}},
			{"openaiModel", &openaiModel{}},
			{"openrouterModel", &openrouterModel{}},
			{"ollamaModel", &ollamaModel{}},
			{"xaiModel", &xaiModel{}},
		} {
			if got := tt.llm.Capabilities(); got != (model.Capabilities{}) {
				t.Errorf("%s.Capabilities() = %+v, want the zero value: this "+
					"transport never reads ResponseSchema, so it cannot accept "+
					"an output schema alongside tools", tt.name, got)
			}
		}
	})
}
