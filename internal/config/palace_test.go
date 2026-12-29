package config

import (
	"encoding/json"
	"testing"
)

func TestPalaceEmbeddingsDisabled(t *testing.T) {
	tests := []struct {
		name string
		json string
		want bool
	}{
		{"no palace section", `{}`, false},
		{"default", `{"palace":{}}`, false},
		{"keyword_only", `{"palace":{"keyword_only":true}}`, true},
		{"deprecated local_embedder", `{"palace":{"local_embedder":true}}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			if err := json.Unmarshal([]byte(tt.json), &cfg); err != nil {
				t.Fatal(err)
			}
			if got := cfg.Palace.EmbeddingsDisabled(); got != tt.want {
				t.Errorf("EmbeddingsDisabled() = %v, want %v", got, tt.want)
			}
		})
	}
}
