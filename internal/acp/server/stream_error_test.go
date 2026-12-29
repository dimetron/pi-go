package server

import (
	"context"
	"errors"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/dimetron/pi-go/internal/run/runtest"
)

type brokenUpdater struct{}

func (brokenUpdater) Update(context.Context, acp.SessionUpdate) error { return errors.New("peer gone") }

// A client that disappears mid-turn must not leave its turn behind for the next
// prompt: neither running nor as unread events.
func TestStreamErrorEndsTheTurn(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("one"), runtest.Reply("two"))})
	h, err := NewPromptHandlerFor(rig.Agent, rig.SessionID, rig.Deps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h(context.Background(), PromptTurn{SessionID: "s", Prompt: "first", Updater: brokenUpdater{}}); err == nil {
		t.Fatal("the stream error was swallowed")
	}
	up := &textUpdater{}
	res, err := h(context.Background(), PromptTurn{SessionID: "s", Prompt: "second", Updater: up})
	if err != nil || res.StopReason != acp.StopReasonEndTurn {
		t.Fatalf("next prompt: %+v, %v", res, err)
	}
	if up.text() != "two" {
		t.Errorf("next prompt rendered %q, want only its own reply", up.text())
	}
}
