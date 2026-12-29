package palace

import (
	"testing"
)

// stubEmbedder stands in for a local (non-Ollama) embedder, which is the only
// property the selection helpers below actually branch on.
type stubEmbedder struct {
	closed bool
}

func (s *stubEmbedder) Embed(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{0.1, 0.2, 0.3}
	}
	return out, nil
}

func (s *stubEmbedder) Close() { s.closed = true }

func TestWithOllamaEmbedder(t *testing.T) {
	tests := []struct {
		name      string
		baseURL   string
		model     string
		wantURL   string
		wantModel string
	}{
		{
			name:      "explicit URL and model are used",
			baseURL:   "http://ollama.internal:11434",
			model:     "nomic-embed-text",
			wantURL:   "http://ollama.internal:11434",
			wantModel: "nomic-embed-text",
		},
		{
			name:      "empty arguments keep the defaults",
			baseURL:   "",
			model:     "",
			wantURL:   DefaultOllamaURL,
			wantModel: DefaultOllamaEmbedModel,
		},
		{
			name:      "an empty URL keeps the default but the model still applies",
			baseURL:   "",
			model:     "custom-model",
			wantURL:   DefaultOllamaURL,
			wantModel: "custom-model",
		},
		{
			name:      "an empty model keeps the default but the URL still applies",
			baseURL:   "http://elsewhere:1234",
			model:     "",
			wantURL:   "http://elsewhere:1234",
			wantModel: DefaultOllamaEmbedModel,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := PalaceConfig{OllamaURL: DefaultOllamaURL, OllamaModel: DefaultOllamaEmbedModel}
			WithOllamaEmbedder(tc.baseURL, tc.model)(&cfg)

			if !cfg.UseOllama {
				t.Error("WithOllamaEmbedder did not set UseOllama")
			}
			if cfg.OllamaURL != tc.wantURL {
				t.Errorf("OllamaURL = %q, want %q", cfg.OllamaURL, tc.wantURL)
			}
			if cfg.OllamaModel != tc.wantModel {
				t.Errorf("OllamaModel = %q, want %q", cfg.OllamaModel, tc.wantModel)
			}
		})
	}
}

func TestEmbedderName(t *testing.T) {
	if got, want := embedderName(&ollamaEmbedder{model: "nomic-embed-text"}), "ollama/nomic-embed-text"; got != want {
		t.Errorf("embedderName(ollama) = %q, want %q", got, want)
	}
	if got := embedderName(&stubEmbedder{}); got != "custom" {
		t.Errorf("embedderName(stub) = %q, want custom", got)
	}
}
