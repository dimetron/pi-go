package tui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"

	agentrun "github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/tools"
)

// backgroundMsg carries a finished background subagent run to the Update loop.
type backgroundMsg struct{ result tools.BackgroundResult }

// waitForBackground blocks on the next finished run; re-armed after delivery.
func waitForBackground(ch <-chan tools.BackgroundResult) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		r, ok := <-ch
		if !ok {
			return nil
		}
		return backgroundMsg{result: r}
	}
}

// NewBackgroundSink returns a sink that hands results to the TUI through ch
// (the channel passed as Config.BackgroundCh), and the channel itself. A full
// channel refuses the result, so the registry holds it instead of losing it.
func NewBackgroundSink() (tools.BackgroundSink, <-chan tools.BackgroundResult) {
	ch := make(chan tools.BackgroundResult, 16)
	return tools.BackgroundSinkFunc(func(r tools.BackgroundResult) error {
		select {
		case ch <- r:
			return nil
		default:
			return fmt.Errorf("tui: background queue full")
		}
	}), ch
}

// handleBackground gives a finished background run to the model as a synthetic
// follow-up: queued behind the running turn, or starting one when idle. The
// transcript says what arrived; the model sees it fenced as subagent output.
func (m *model) handleBackground(msg backgroundMsg) (tea.Model, tea.Cmd) {
	rearm := waitForBackground(m.cfg.BackgroundCh)
	if m.undo != nil {
		m.heldBackground = append(m.heldBackground, msg.result)
		return m, rearm
	}
	return m, tea.Batch(m.deliverBackground(msg.result), rearm)
}

func (m *model) deliverBackground(r tools.BackgroundResult) tea.Cmd {
	note := fmt.Sprintf("Background subagent %s (%s) finished: %s", r.Handle, r.Result.Agent, r.Result.Status)
	sess := m.runSession()
	if sess == nil {
		m.chatModel.AppendNotice(note + " — no session to deliver it to.")
		return nil
	}
	text := agentrun.FormatBackgroundResult(r)
	if m.running {
		if err := sess.Submit(agentrun.Input{Text: text, Synthetic: true}, agentrun.FollowUp); err != nil {
			m.chatModel.AppendNotice(note + fmt.Sprintf(" — could not deliver it (%v).", err))
			return nil
		}
		m.chatModel.AppendMeta(note + "; the model gets it when this turn ends.")
		return nil
	}
	m.chatModel.AppendMeta(note)
	m.chatModel.Messages = append(m.chatModel.Messages, message{role: "assistant", content: ""})
	m.chatModel.Streaming, m.chatModel.Thinking = "", ""
	m.running = true
	m.chatModel.Scroll = 0
	if m.face != nil {
		m.face.SetMood(MoodThinking)
	}
	return tea.Batch(m.startSyntheticLoop(text), matrixTickCmd())
}

// startSyntheticLoop is startAgentLoop for a turn the TUI starts itself.
func (m *model) startSyntheticLoop(text string) tea.Cmd {
	ch := make(chan agentMsg, 64)
	m.agentCh = ch
	agentCtx, agentCancel := m.newAgentCtx()
	m.agentCancel = agentCancel
	cfg := m.agentRun()
	cfg.synthetic = true
	go m.runAgentLoop(agentCtx, text, ch, cfg)
	return waitForAgent(m.agentCh)
}
