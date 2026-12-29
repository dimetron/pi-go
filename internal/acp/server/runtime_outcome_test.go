package server

import (
	"context"
	"errors"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/dimetron/pi-go/internal/acp/server/adapter"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

func TestStopReasonForEveryOutcome(t *testing.T) {
	want := map[run.Outcome]acp.StopReason{
		run.OutcomeDone:      acp.StopReasonEndTurn,
		run.OutcomeEmpty:     acp.StopReasonEndTurn,
		run.OutcomeError:     acp.StopReasonEndTurn,
		run.OutcomeBudget:    acp.StopReasonMaxTurnRequests,
		run.OutcomeLoop:      acp.StopReasonMaxTurnRequests,
		run.OutcomeTruncated: acp.StopReasonMaxTokens,
		run.OutcomeRefused:   acp.StopReasonRefusal,
		run.OutcomeStopped:   acp.StopReasonCancelled,
	}
	for o, w := range want {
		if got := StopReasonFor(o); got != w {
			t.Errorf("StopReasonFor(%s) = %q, want %q", o, got, w)
		}
	}
}

// A failed turn is an error to the client, not an empty answer.
func TestTurnResultSurfacesTheTurnError(t *testing.T) {
	stream := adapter.New(&textUpdater{})
	boom := errors.New("provider down")
	if _, err := turnResult(run.Event{Kind: run.KindTurnEnd, Outcome: run.OutcomeError, Err: boom}, stream); !errors.Is(err, boom) {
		t.Errorf("err = %v, want it to wrap the turn error", err)
	}
	res, err := turnResult(run.Event{Kind: run.KindTurnEnd, Outcome: run.OutcomeRefused}, stream)
	if err != nil || res.StopReason != acp.StopReasonRefusal {
		t.Errorf("res = %+v, err = %v", res, err)
	}
}

func TestPromptHandlerRefusesWithoutASessionID(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Faults()[0])
	if _, err := NewPromptHandlerFor(rig.Agent, "", rig.Deps); err == nil {
		t.Fatal("a handler was built without a session id")
	}
}

// A canceled request ends the turn as canceled, and the session stays usable
// for the next prompt.
func TestCanceledPromptEndsCancelledAndSessionSurvives(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("one"), runtest.Reply("two"))})
	h, err := NewPromptHandlerFor(rig.Agent, rig.SessionID, rig.Deps)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := h(ctx, PromptTurn{SessionID: "s", Prompt: "first", Updater: &textUpdater{}})
	if err != nil || res.StopReason != acp.StopReasonCancelled {
		t.Fatalf("canceled prompt: %+v, %v", res, err)
	}
	up := &textUpdater{}
	res, err = h(context.Background(), PromptTurn{SessionID: "s", Prompt: "second", Updater: up})
	if err != nil || res.StopReason != acp.StopReasonEndTurn {
		t.Fatalf("prompt after cancel: %+v, %v", res, err)
	}
}

func TestSessionMemoryArmIsANoOpWithoutAStore(t *testing.T) {
	var none *sessionMemory
	none.arm(context.Background(), "s")
	(&sessionMemory{}).arm(context.Background(), "s")
}
