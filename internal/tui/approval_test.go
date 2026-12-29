package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/dimetron/pi-go/internal/permission"
)

func key(code rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: code, Text: string(code)} }

// ask runs Approve on its own goroutine, as the agent does, and delivers the
// question to the model.
func ask(ctx context.Context, t *testing.T, m *model, a *Approvals) <-chan permission.Decision {
	t.Helper()
	out := make(chan permission.Decision, 1)
	go func() {
		d, _ := a.Approve(ctx, permission.Request{Tool: "bash", Class: permission.Exec, Subject: "git push"})
		out <- d
	}()
	msg := waitForApproval(a)()
	am, ok := msg.(approvalAskMsg)
	if !ok {
		t.Fatalf("waitForApproval returned %T", msg)
	}
	m.Update(am)
	if m.approval == nil {
		t.Fatal("question not shown")
	}
	return out
}

func decision(t *testing.T, ch <-chan permission.Decision) permission.Decision {
	t.Helper()
	select {
	case d := <-ch:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("Approve did not return")
		return 0
	}
}

func TestApprovals_Answers(t *testing.T) {
	cases := []struct {
		name string
		key  rune
		want permission.Decision
	}{
		{"once", 'y', permission.AllowOnce},
		{"always", 'a', permission.AllowAlways},
		{"deny", 'n', permission.DenyOnce},
		{"esc denies", tea.KeyEsc, permission.DenyOnce},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, a := newTestModel(t), NewApprovals()
			m.cfg.Approvals = a
			out := ask(context.Background(), t, m, a)
			text := m.chatModel.Messages[len(m.chatModel.Messages)-1].content
			if !strings.Contains(text, "bash: git push") || !strings.Contains(text, "Esc") {
				t.Errorf("prompt text %q lacks the call or the keys", text)
			}
			m.Update(tea.KeyPressMsg{Code: c.key})
			if got := decision(t, out); got != c.want {
				t.Errorf("decision = %v, want %v", got, c.want)
			}
			if m.approval != nil {
				t.Error("question still pending after the answer")
			}
		})
	}
}

// Enter is what users hit by accident; only an explicit y approves.
func TestApprovals_EnterDoesNotApprove(t *testing.T) {
	m, a := newTestModel(t), NewApprovals()
	out := ask(context.Background(), t, m, a)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.approval == nil {
		t.Fatal("Enter answered the question")
	}
	select {
	case d := <-out:
		t.Fatalf("Approve returned %v on Enter", d)
	default:
	}
	m.Update(key('n'))
	decision(t, out)
}

func TestApprovals_StrayKeysDoNotAnswer(t *testing.T) {
	m, a := newTestModel(t), NewApprovals()
	out := ask(context.Background(), t, m, a)
	m.Update(key('x'))
	m.Update(key('q'))
	if m.approval == nil {
		t.Fatal("a stray key answered the question")
	}
	select {
	case d := <-out:
		t.Fatalf("Approve returned %v on a stray key", d)
	default:
	}
	m.Update(key('n'))
	decision(t, out)
}

func TestApprovals_CanceledTurnDenies(t *testing.T) {
	m, a := newTestModel(t), NewApprovals()
	ctx, cancel := context.WithCancel(context.Background())
	out := ask(ctx, t, m, a)
	cancel()
	if d := decision(t, out); d != permission.DenyOnce {
		t.Errorf("canceled ask = %v, want deny", d)
	}
	// The TUI drops the stale question when the turn ends.
	m.handleAgentDone(agentDoneMsg{})
	if m.approval != nil {
		t.Error("question survived the end of the turn")
	}
}

func TestApprovals_ClosedDeniesWithoutBlocking(t *testing.T) {
	a := NewApprovals()
	a.Close()
	d, err := a.Approve(context.Background(), permission.Request{Tool: "bash"})
	if d != permission.DenyOnce || err != nil {
		t.Errorf("Approve after Close = %v, %v", d, err)
	}
}
