package run_test

import (
	"context"
	"testing"
	"time"

	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
	pisession "github.com/dimetron/pi-go/internal/session"
)

var _ run.Agent = (*agent.Agent)(nil)

// The production wiring: the Hub's callbacks go to agent.Config, the same Hub
// to run.New. The step budget and the sequential batch both work through it.
func TestWiringThroughTheRealAgent(t *testing.T) {
	svc, err := pisession.NewFileService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub := run.NewHub(run.HubConfig{Sessions: svc})
	rec := &runtest.Recorder{Hold: time.Millisecond, Unsafe: true}
	m := runtest.NewModel(runtest.Script(
		runtest.Call("write", "a", "b"), runtest.Call("write", "c"), runtest.Call("write", "d"))...)
	ag, err := agent.New(agent.Config{
		Model:                m,
		Tools:                []tool.Tool{rec.Tool(t, "write")},
		SessionService:       svc,
		BeforeModelCallbacks: []agent.BeforeModelCallback{hub.BeforeModel()},
		AfterModelCallbacks:  hub.AfterModelChain(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sid, _, err := ag.CreateSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s, err := run.New(run.Config{Agent: ag, SessionID: sid, Hub: hub, MaxSteps: 3, Retry: fastRetry})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(s) })
	ch, cancel := s.Subscribe()
	defer cancel()
	if err := s.Submit(run.Input{Text: "go"}, run.FollowUp); err != nil {
		t.Fatal(err)
	}
	var end run.Event
	for ev := range ch {
		if ev.Kind == run.KindTurnEnd {
			end = ev
			break
		}
	}
	if end.Outcome != run.OutcomeBudget {
		t.Fatalf("outcome = %v (%v)", end.Outcome, end.Err)
	}
	if m.Calls() != 3 || rec.Racy != 3 || rec.MaxLive != 1 {
		t.Errorf("model calls %d, writes %d, max live %d", m.Calls(), rec.Racy, rec.MaxLive)
	}
}
