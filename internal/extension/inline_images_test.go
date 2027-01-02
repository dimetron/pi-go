package extension

import "testing"

// TestProviderForwardsInlineImages pins which providers can carry an image
// part. Adding one here without teaching its adapter to convert InlineData
// makes read_image silently blind.
func TestProviderForwardsInlineImages(t *testing.T) {
	for _, p := range []string{"gemini", "ollama", "openai", "agentgateway"} {
		if !ProviderForwardsInlineImages(p) {
			t.Errorf("ProviderForwardsInlineImages(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"azure", "anthropic", "mistral", "openrouter", "xai", "opencode", "", "unknown"} {
		if ProviderForwardsInlineImages(p) {
			t.Errorf("ProviderForwardsInlineImages(%q) = true; not enabled for it", p)
		}
	}
}
