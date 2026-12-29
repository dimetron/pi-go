package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/run/runtest"
)

// Steering: a prompt typed while a turn runs is submitted to the run session as
// a steer. It reaches the model at the next step and does not cancel the tools
// that are running.

func steerModel(t *testing.T, f runtest.Fault) (*model, *runtest.Rig) {
	t.Helper()
	rig := runtest.NewRig(t, f)
	m := newTestModel(t)
	m.cfg.Agent, m.cfg.SessionID, m.cfg.Run = rig.Agent, rig.SessionID, rig.Deps
	t.Cleanup(m.stopRunSession)
	return m, rig
}

func TestSteer_ReachesNextStepWithoutCancelingTurn(t *testing.T) {
	m, rig := steerModel(t, runtest.Fault{
		Steps: runtest.Script(runtest.After(300*time.Millisecond, runtest.Call("read", "a1")), runtest.Reply("all done")),
		Tool:  "read",
	})
	m.agentCh = make(chan agentMsg, 64)
	run := m.agentRun()
	go m.runAgentLoop(context.Background(), "start", m.agentCh, run)
	m.running = true

	time.Sleep(100 * time.Millisecond) // the first model call is in flight
	if _, cmd := m.steerPrompt("actually, do X instead", nil); cmd != nil {
		t.Fatal("steer returned a command; it must only submit to the session")
	}
	if len(m.pendingPrompts) != 0 {
		t.Fatalf("pending = %d, want 0: a steer is not queued behind the turn", len(m.pendingPrompts))
	}

	var sawInput, sawResult, sawText bool
	timeout := time.After(20 * time.Second)
loop:
	for {
		select {
		case msg, ok := <-m.agentCh:
			if !ok {
				break loop
			}
			switch v := msg.(type) {
			case agentInputMsg:
				sawInput = v.text == "actually, do X instead"
			case agentToolResultMsg:
				sawResult = true
			case agentTextMsg:
				sawText = sawText || strings.Contains(v.text, "all done")
			case agentDoneMsg:
				if v.err != nil {
					t.Fatalf("turn failed: %v", v.err)
				}
			}
		case <-timeout:
			t.Fatal("turn did not finish")
		}
	}
	if !sawInput {
		t.Error("the steer was never announced to the transcript")
	}
	if !sawResult || !sawText {
		t.Errorf("tool result seen = %v, final text seen = %v; the steer must not cut the turn short", sawResult, sawText)
	}
	reqs := rig.Model.Requests()
	last := reqs[len(reqs)-1]
	if runtest.Count(last, "user:text:actually, do X instead") != 1 {
		t.Errorf("last model request lacks the steer: %v", last)
	}
}

// With no turn running a steer has nothing to steer; handleInputSubmit starts a
// turn instead, and a steer with no session falls back to the queue.
func TestSteer_WithoutSessionQueues(t *testing.T) {
	m := newTestModel(t)
	m.running = true
	m.cfg.Agent = nil
	_, _ = m.steerPrompt("later", nil)
	if got := len(m.pendingPrompts); got != 1 {
		t.Fatalf("pending = %d, want 1", got)
	}
}
