package appinit

import (
	"testing"

	"google.golang.org/adk/v2/session"

	"github.com/dimetron/pi-go/internal/config"
)

func TestResolveMaxSteps(t *testing.T) {
	cfg := config.Config{MaxSteps: 40}
	for _, tt := range []struct{ flag, want int }{{0, 40}, {7, 7}, {-1, -1}} {
		if got := ResolveMaxSteps(cfg, tt.flag); got != tt.want {
			t.Errorf("ResolveMaxSteps(flag=%d) = %d, want %d", tt.flag, got, tt.want)
		}
	}
}

func TestWireRunInstallsTheHubCallbacks(t *testing.T) {
	var cb Callbacks
	deps := WireRun(&cb, session.InMemoryService(), 12)
	if deps.Hub == nil || deps.MaxSteps != 12 {
		t.Fatalf("deps = %+v", deps)
	}
	if len(cb.BeforeModel) != 1 || len(cb.AfterModel) != 1 {
		t.Fatalf("callbacks = %d before, %d after; want the Hub's one each", len(cb.BeforeModel), len(cb.AfterModel))
	}
	var nilDeps *RunDeps
	if _, err := nilDeps.NewSession(nil, "s"); err == nil {
		t.Error("NewSession with no agent succeeded")
	}
}
