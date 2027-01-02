package config

import (
	"encoding/json"
	"testing"
)

func TestLSPAutoInstall(t *testing.T) {
	for in, want := range map[string]bool{
		`{}`:                              true,
		`{"lsp": {}}`:                     true,
		`{"lsp": {"autoInstall": true}}`:  true,
		`{"lsp": {"autoInstall": false}}`: false,
	} {
		var cfg Config
		if err := json.Unmarshal([]byte(in), &cfg); err != nil {
			t.Fatal(err)
		}
		if got := cfg.LSPAutoInstall(); got != want {
			t.Errorf("%s: LSPAutoInstall() = %v, want %v", in, got, want)
		}
	}
}
