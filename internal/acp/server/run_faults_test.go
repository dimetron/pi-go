package server

import (
	"context"
	"strings"
	"sync"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/dimetron/pi-go/internal/run/runtest"
)

// textUpdater collects the assistant text the peer would see.
type textUpdater struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (u *textUpdater) Update(_ context.Context, up acp.SessionUpdate) error {
	if up.AgentMessageChunk != nil && up.AgentMessageChunk.Content.Text != nil {
		u.mu.Lock()
		u.buf.WriteString(up.AgentMessageChunk.Content.Text.Text)
		u.mu.Unlock()
	}
	return nil
}

func (u *textUpdater) text() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.buf.String()
}

// The L1 fault set through the ACP prompt handler: each fault shows the user
// its reply and notice, and the stop reason says how the turn ended.
func TestPromptHandlerRendersTheFaultSet(t *testing.T) {
	wantStop := map[string]acp.StopReason{
		"transient": acp.StopReasonEndTurn,
		"truncated": acp.StopReasonEndTurn, // continued once, then answered
		"refusal":   acp.StopReasonRefusal,
		"empty":     acp.StopReasonEndTurn,
		"overflow":  acp.StopReasonEndTurn,
		"loop":      acp.StopReasonEndTurn, // recovered after one reminder
		"budget":    acp.StopReasonMaxTurnRequests,
	}
	for _, f := range runtest.Faults() {
		t.Run(f.Name, func(t *testing.T) {
			rig := runtest.NewRig(t, f)
			h, err := NewPromptHandlerFor(rig.Agent, rig.SessionID, rig.Deps)
			if err != nil {
				t.Fatal(err)
			}
			up := &textUpdater{}
			res, err := h(context.Background(), PromptTurn{SessionID: "s", Prompt: f.Prompt, Updater: up})
			out := up.text()
			if err != nil {
				out += err.Error()
			}
			if missing := f.Check(out); len(missing) > 0 {
				t.Errorf("ACP output lacks %q\noutput: %q", missing, out)
			}
			if want := wantStop[f.Name]; err == nil && res.StopReason != want {
				t.Errorf("stop reason = %q, want %q", res.StopReason, want)
			}
		})
	}
}
