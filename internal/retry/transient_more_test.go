package retry

import (
	"errors"
	"testing"
)

func TestIsTransientAdditionalFaults(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want bool
	}{
		{"connection closed", "Post https://x: connection closed before response", true},
		{"closed network connection", "read tcp: use of closed network connection", true},
		{"upstream connect error", "upstream connect error or disconnect/reset before headers", true},
		{"upstream sse", "upstream SSE failure: stream ended", true},
		{"streamed api_error", `stream error: {"type":"error","error":{"type":"api_error","message":"Internal server issue"}}`, true},
		{"cloudflare 525", "HTTP 525: SSL handshake failed", true},
		{"rate increased too quickly", "Request rate increased too quickly. Please scale up gradually", true},
		{"openrouter empty response", "openrouter: empty response from provider", true},
		// Terminal wording still wins over a transient match.
		{"api_error with usage limit", `api_error: you have reached your usage limit`, false},
		{"525 with unauthorized", "525 unauthorized", false},
		{"unrelated", "model not supported", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransient(errors.New(tc.msg)); got != tc.want {
				t.Errorf("IsTransient(%q) = %v, want %v", tc.msg, got, tc.want)
			}
		})
	}
}
