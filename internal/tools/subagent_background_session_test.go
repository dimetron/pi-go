package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/subagent"
)

func startFor(t *testing.T, orch *subagent.Orchestrator, reg *BackgroundRegistry, session string) string {
	t.Helper()
	h, err := reg.Start(orch, subagent.AgentInput{Type: "explore", Prompt: "x", Attribution: parentAttributionFor(session)}, "x", spillTarget{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func waitAll(t *testing.T, reg *BackgroundRegistry) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := reg.WaitBackground(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBackground_SessionsAreIsolated(t *testing.T) {
	dir := t.TempDir()
	orch := fakeChildOrch(t, gatedChild(dir))
	reg := NewBackgroundRegistry()
	reg.IsolateSessions()
	reg.SetSink(&collectSink{fail: errors.New("closed")})
	t.Cleanup(reg.Shutdown)
	a, b := startFor(t, orch, reg, "A"), startFor(t, orch, reg, "B")
	waitPids(t, dir, 2)

	list, err := backgroundList(reg, "B")
	if err != nil || len(list.Jobs) != 1 || list.Jobs[0].Handle != b {
		t.Fatalf("B lists %+v, %v", list.Jobs, err)
	}
	if _, err := backgroundStop(reg, "B", a); err == nil {
		t.Error("B stopped a run of A")
	}
	if _, err := backgroundStop(reg, "B", "all"); err != nil {
		t.Fatal(err)
	}
	if reg.Running() != 1 {
		t.Fatalf("running = %d, want A's run to go on", reg.Running())
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitAll(t, reg)
	if got := reg.DrainHeldFor("B"); len(got) != 0 {
		t.Errorf("B was given %+v", got)
	}
	if got := reg.DrainHeldFor("A"); len(got) != 1 || got[0].Handle != a || got[0].SessionID != "A" {
		t.Errorf("A was given %+v", got)
	}
}

// A run is not over until its result has arrived: a one-shot front end closes
// the session as soon as nothing is left to wait for.
func TestBackground_WaitCoversDelivery(t *testing.T) {
	orch := fakeChildOrch(t, `printf '{"type":"text_delta","delta":"x"}\n'`)
	reg := NewBackgroundRegistry()
	delivering, release := make(chan struct{}), make(chan struct{})
	reg.SetSink(BackgroundSinkFunc(func(BackgroundResult) error {
		close(delivering)
		<-release
		return nil
	}))
	t.Cleanup(reg.Shutdown)
	startFor(t, orch, reg, "A")
	<-delivering
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := reg.WaitBackground(ctx); err == nil || reg.Running() != 1 {
		t.Errorf("wait = %v, running = %d while the result was being delivered", err, reg.Running())
	}
	close(release)
	waitAll(t, reg)
}
