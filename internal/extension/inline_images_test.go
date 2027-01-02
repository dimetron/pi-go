package extension

import "testing"

// TestProviderForwardsInlineImages pins which providers can carry an image
// part. Adding one here without teaching its adapter to convert InlineData
// makes read_image silently blind.
func TestProviderForwardsInlineImages(t *testing.T) {
	for _, p := range []string{"gemini", "ollama", "openai", "agentgateway"} {
		if !providerForwardsInlineImages(p) {
			t.Errorf("providerForwardsInlineImages(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"azure", "anthropic", "mistral", "openrouter", "xai", "opencode", "", "unknown"} {
		if providerForwardsInlineImages(p) {
			t.Errorf("providerForwardsInlineImages(%q) = true; not enabled for it", p)
		}
	}
}
