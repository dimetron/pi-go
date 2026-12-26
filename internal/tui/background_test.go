package tui

import (
	"strings"
	"testing"
	"time"

	agentrun "github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
	"github.com/dimetron/pi-go/internal/tools"
)

func bgResult() tools.BackgroundResult {
	return tools.BackgroundResult{Handle: "bg-1", Task: "scan", Result: tools.AgentResult{
		Agent: "explore", Status: tools.StatusAnswered, Result: "found 3 files"}}
}

func TestBackgroundSink_RefusesWhenFull(t *testing.T) {
	sink, ch := NewBackgroundSink()
	for range cap(ch) {
		if err := sink.DeliverBackground(bgResult()); err != nil {
			t.Fatal(err)
		}
	}
	if err := sink.DeliverBackground(bgResult()); err == nil {
		t.Error("a full queue must refuse, so the registry holds the result")
	}
}

func TestBackground_NoSessionShowsNotice(t *testing.T) {
	m := newTestModel(t)
	m.handleBackground(backgroundMsg{result: bgResult()})
	if got := lastNotice(m); !strings.Contains(got, "bg-1") || !strings.Contains(got, "no session") {
		t.Errorf("notice = %q", got)
	}
}

// An idle TUI starts a synthetic turn for the result: the model replies, and
// the turn is not announced as user input.
func TestBackground_IdleStartsSyntheticTurn(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("noted the scan"))})
	m := newTestModel(t)
	m.cfg.Agent, m.cfg.SessionID, m.cfg.Run = rig.Agent, rig.SessionID, rig.Deps
	t.Cleanup(m.stopRunSession)

	_, cmd := m.handleBackground(backgroundMsg{result: bgResult()})
	if cmd == nil || !m.running || m.agentCh == nil {
		t.Fatal("the idle TUI did not start a turn")
	}
	var text strings.Builder
	timeout := time.After(20 * time.Second)
	for done := false; !done; {
		select {
		case msg, ok := <-m.agentCh:
			if !ok {
				done = true
				break
			}
			switch v := msg.(type) {
			case agentTextMsg:
				text.WriteString(v.text)
			case agentInputMsg:
				t.Errorf("synthetic turn announced as user input: %q", v.text)
			case agentDoneMsg:
				if v.err != nil {
					t.Fatalf("turn failed: %v", v.err)
				}
				done = true
			}
		case <-timeout:
			t.Fatal("turn did not finish")
		}
	}
	if !strings.Contains(text.String(), "noted the scan") {
		t.Errorf("reply = %q", text.String())
	}
}

func TestWaitForBackground(t *testing.T) {
	if waitForBackground(nil) != nil {
		t.Error("a nil channel must not arm a wait")
	}
	ch := make(chan tools.BackgroundResult, 1)
	ch <- bgResult()
	msg, ok := waitForBackground(ch)().(backgroundMsg)
	if !ok || msg.result.Handle != "bg-1" {
		t.Fatalf("msg = %#v", msg)
	}
	close(ch)
	if got := waitForBackground(ch)(); got != nil {
		t.Errorf("a closed channel produced %#v", got)
	}
}

// A result that arrives during a turn is queued for the model rather than
// starting a second turn, and the transcript says so.
func TestBackground_DuringTurnIsQueuedBehindIt(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("noted"))})
	m := newTestModel(t)
	m.cfg.Agent, m.cfg.SessionID, m.cfg.Run = rig.Agent, rig.SessionID, rig.Deps
	t.Cleanup(m.stopRunSession)
	m.running = true

	_, cmd := m.handleBackground(backgroundMsg{result: bgResult()})
	if cmd != nil && m.agentCh != nil {
		t.Error("a second turn was started while one was running")
	}
	if got := lastNotice(m); !strings.Contains(got, "the model gets it when this turn ends") {
		t.Errorf("notice = %q", got)
	}
	// The session took the result as a synthetic follow-up and runs it.
	deadline := time.Now().Add(20 * time.Second)
	for rig.Model.Calls() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the queued result never reached the model")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if reqs := rig.Model.Requests(); !strings.Contains(strings.Join(reqs[0], "\n"), "Background subagent finished") {
		t.Errorf("the model's request lacks the result: %v", reqs[0])
	}
	select { // let the turn finish writing the session before the dir is removed
	case <-m.runSession().Idle():
	case <-time.After(20 * time.Second):
		t.Fatal("the queued turn never finished")
	}
}

func TestBackground_RefusedDeliveryIsReported(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("x"))})
	m := newTestModel(t)
	m.cfg.Agent, m.cfg.SessionID, m.cfg.Run = rig.Agent, rig.SessionID, rig.Deps
	t.Cleanup(m.stopRunSession)
	sess := m.runSession()
	sess.Stop(agentrun.StopShutdown)
	<-sess.Done()
	m.running = true
	m.handleBackground(backgroundMsg{result: bgResult()})
	if got := lastNotice(m); !strings.Contains(got, "could not deliver it") {
		t.Errorf("notice = %q", got)
	}
}
