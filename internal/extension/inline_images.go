package extension

// ProviderForwardsInlineImages reports whether the model adapter behind a
// provider puts genai InlineData image parts on the wire.
//
//   - gemini hands genai.Content to the SDK unchanged.
//   - ollama sends them in the message's images field.
//   - openai and agentgateway send image_url / input_image data URLs. (The
//     gateway's Gemini routes use the native Gemini client.)
//
// Those adapters also resend without the images when a model rejects them, so
// a text-only model behind one of these providers is safe; see
// generateWithImageFallback in internal/provider/images.go.
//
// The remaining providers stay off: anthropic has its own conversion that drops
// InlineData, and azure, mistral, openrouter and xai share a converter that
// now sends images but are neither tested with them nor, apart from azure,
// covered by the resend. An InlineData part handed to an adapter that does not
// convert it is dropped without a word.
//
// It lives here rather than beside the adapters because piagent imports this
// package and is walled off from internal/provider by TestPiagentStaysIsolated.
func ProviderForwardsInlineImages(providerName string) bool {
	switch providerName {
	case "gemini", "ollama", "openai", "agentgateway":
		return true
	default:
		return false
	}
}
