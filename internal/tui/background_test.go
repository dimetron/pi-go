package tui

import (
	"strings"
	"testing"
	"time"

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
