package tui

import (
	"context"
	"fmt"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/dimetron/pi-go/internal/permission"
)

// Approvals is the TUI's permission.Approver. The policy asks from the agent's
// goroutine; the question is delivered to the Update loop, shown in the
// transcript, and answered with a key: y once, a always, n (or Esc) deny.
//
// It never writes to stdout or stderr: the question is rendered by the TUI.
type Approvals struct {
	ch     chan approvalAsk
	closed chan struct{}
	once   sync.Once
}

// approvalAsk is one pending question and the channel its answer goes to.
type approvalAsk struct {
	req   permission.Request
	reply chan permission.Decision // buffered: the answerer never blocks
}

// NewApprovals returns an Approver whose questions surface in the TUI once it
// is passed as Config.Approvals (or InitResult.Approvals).
func NewApprovals() *Approvals {
	return &Approvals{ch: make(chan approvalAsk), closed: make(chan struct{})}
}

// Close makes pending and future questions answer "deny". Call it when the TUI
// exits, so a call waiting on a prompt nobody can answer is refused rather
// than hanging.
func (a *Approvals) Close() { a.once.Do(func() { close(a.closed) }) }

// Approve implements permission.Approver. It returns when the user answers,
// ctx is canceled (the turn was stopped) or the TUI closed.
func (a *Approvals) Approve(ctx context.Context, req permission.Request) (permission.Decision, error) {
	ask := approvalAsk{req: req, reply: make(chan permission.Decision, 1)}
	select {
	case a.ch <- ask:
	case <-ctx.Done():
		return permission.DenyOnce, ctx.Err()
	case <-a.closed:
		return permission.DenyOnce, nil
	}
	select {
	case d := <-ask.reply:
		return d, nil
	case <-ctx.Done():
		return permission.DenyOnce, ctx.Err()
	case <-a.closed:
		return permission.DenyOnce, nil
	}
}

// approvalAskMsg delivers a question to the Update loop.
type approvalAskMsg struct{ ask approvalAsk }

// waitForApproval blocks on the next question. Re-armed after each delivery.
func waitForApproval(a *Approvals) tea.Cmd {
	if a == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case ask := <-a.ch:
			return approvalAskMsg{ask: ask}
		case <-a.closed:
			return nil
		}
	}
}

// handleApprovalAsk shows the question. The policy asks one at a time, so a
// second question can only arrive after the first was answered or abandoned;
// an abandoned one is denied here.
func (m *model) handleApprovalAsk(msg approvalAskMsg) (tea.Model, tea.Cmd) {
	m.resolveApproval(permission.DenyOnce, "")
	ask := msg.ask
	m.approval = &ask
	r := ask.req
	what := r.Tool
	if r.Subject != "" {
		what = fmt.Sprintf("%s: %s", r.Tool, r.Subject)
	}
	m.chatModel.AppendNotice(fmt.Sprintf(
		"Permission needed — %s\n[y] allow once   [a] always allow   [n] deny   (Esc denies)", what))
	return m, waitForApproval(m.cfg.Approvals)
}

// resolveApproval answers the pending question, if any.
func (m *model) resolveApproval(d permission.Decision, label string) {
	if m.approval == nil {
		return
	}
	select {
	case m.approval.reply <- d:
	default:
	}
	m.approval = nil
	if label != "" {
		m.chatModel.AppendMeta(label)
	}
}

// handleApprovalKey answers the permission question. It swallows every other
// key so a stray press cannot approve, and works while the agent runs.
func (m *model) handleApprovalKey(key tea.Key) (tea.Model, tea.Cmd, bool) {
	if m.approval == nil {
		return nil, nil, false
	}
	switch {
	case key.Code == 'y':
		m.resolveApproval(permission.AllowOnce, "Allowed once.")
	case key.Code == 'a':
		m.resolveApproval(permission.AllowAlways, "Allowed; will not ask again for this.")
	case key.Code == 'n' || isCancelKey(key):
		m.resolveApproval(permission.DenyOnce, "Denied.")
	}
	return m, nil, true
}
