package piagent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/palace"
)

// A session looks for the embedding model on the configured daemon, as mining
// does. With another one, query and stored vectors could not be compared.
func TestSetupPalaceUsesTheConfiguredOllama(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "palace.db")
	p, err := palace.New(palace.WithDBPath(dbPath), palace.WithKeywordOnly())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.AddDrawer(context.Background(), palace.DrawerInput{Wing: "w", Room: "r", Content: "some content to find", Importance: 5}); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"models":[{"name":"my-embedder"}]}`))
	}))
	t.Cleanup(srv.Close)

	enabled := true
	cfg := config.Config{Palace: &config.PalaceConfig{Enabled: &enabled, DBPath: dbPath, OllamaURL: srv.URL, OllamaModel: "my-embedder"}}
	tools, _, closePalace := setupPalace(options{palaceEnabled: true}, cfg, nil)
	t.Cleanup(closePalace)
	if asked.Load() == 0 {
		t.Error("the configured Ollama was never contacted")
	}
	if len(tools) == 0 {
		t.Error("no palace tools")
	}
}
