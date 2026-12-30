package cli

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/appinit"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
	"github.com/dimetron/pi-go/internal/tools"
)

func untilTurnEnd(t *testing.T, o *oneShot) {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case ev, ok := <-o.Events:
			if !ok {
				t.Fatal("events closed before the turn ended")
			}
			if ev.Kind == run.KindTurnEnd {
				return
			}
		case <-timeout:
			t.Fatal("turn did not end")
		}
	}
}

func TestOneShotMore(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("first"), runtest.Reply("second"))})
	reg := tools.NewBackgroundRegistry()
	t.Cleanup(reg.Shutdown)
	deps := *rig.Deps
	deps.Background, deps.BackgroundWait = reg, time.Second

	o, err := startOneShot(context.Background(), &deps, rig.Agent, rig.SessionID, "go")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Close)
	untilTurnEnd(t, o)

	// A delivered result runs as a follow-up turn. It must be reported even when
	// that turn is already over, because its events have not been read yet.
	if err := run.BackgroundSink(o.sess).DeliverBackground(tools.BackgroundResult{Handle: "bg-1",
		Result: tools.AgentResult{Agent: "explore", Status: tools.StatusAnswered, Result: "ok"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-o.sess.Idle():
	case <-time.After(20 * time.Second):
		t.Fatal("the follow-up turn did not finish")
	}
	if follows, _ := o.more(context.Background()); !follows {
		t.Fatal("a delivered background result must run as a follow-up turn")
	}
	untilTurnEnd(t, o)

	// Every turn end read, nothing running, nothing queued: the run is over.
	if follows, note := o.more(context.Background()); follows || note != "" {
		t.Fatalf("all turns read: follows=%v note=%q", follows, note)
	}
}

func TestOneShotMore_WithoutRegistry(t *testing.T) {
	o := &oneShot{}
	if follows, _ := o.more(context.Background()); follows {
		t.Error("no registry, no follow-up")
	}
}

func TestBackgroundTimeoutDefault(t *testing.T) {
	var d *appinit.RunDeps
	if got := d.BackgroundWaitTimeout(); got != 20*time.Minute {
		t.Errorf("default = %v, want the subagent absolute timeout (20m)", got)
	}
	d = &appinit.RunDeps{BackgroundWait: 3 * time.Second}
	if got := d.BackgroundWaitTimeout(); got != 3*time.Second {
		t.Errorf("got %v", got)
	}
}

func TestBackgroundTimeoutFlagRegistered(t *testing.T) {
	cmd := newRootCmd()
	f := cmd.Flags().Lookup("background-timeout")
	if f == nil || f.DefValue != "0s" {
		t.Fatalf("--background-timeout missing or wrong default: %+v", f)
	}
}

func TestStartOneShotRefusals(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("x"))})
	if _, err := startOneShot(context.Background(), rig.Deps, rig.Agent, "", "go"); err == nil {
		t.Error("an empty session id was accepted")
	}
	// An empty prompt is refused after the session exists: the half-built
	// session must be closed, not leaked.
	if o, err := startOneShot(context.Background(), rig.Deps, rig.Agent, rig.SessionID, "  "); err == nil {
		o.Close()
		t.Error("an empty prompt was accepted")
	}
}

func TestOneShotMoreStopsWhenTheContextIsDone(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("first"))})
	reg := tools.NewBackgroundRegistry()
	t.Cleanup(reg.Shutdown)
	deps := *rig.Deps
	deps.Background = reg
	o, err := startOneShot(context.Background(), &deps, rig.Agent, rig.SessionID, "go")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Close)
	untilTurnEnd(t, o)
	if err := run.BackgroundSink(o.sess).DeliverBackground(tools.BackgroundResult{Handle: "bg-1"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if follows, _ := o.more(ctx); follows {
		t.Error("a canceled run waited for a follow-up")
	}
}

func TestTurnErrorByOutcome(t *testing.T) {
	boom := errors.New("boom")
	for _, tt := range []struct {
		ev   run.Event
		want error
	}{
		{run.Event{Outcome: run.OutcomeDone}, nil},
		{run.Event{Outcome: run.OutcomeBudget}, nil},
		{run.Event{Outcome: run.OutcomeTruncated}, nil},
		{run.Event{Outcome: run.OutcomeRefused}, nil},
		{run.Event{Outcome: run.OutcomeStopped}, nil},
		{run.Event{Outcome: run.OutcomeError, Err: boom}, boom},
		{run.Event{Outcome: run.OutcomeLoop, Err: boom}, boom},
		{run.Event{Outcome: run.OutcomeEmpty}, errEmptyReply},
	} {
		if got := turnError(tt.ev); !errors.Is(got, tt.want) {
			t.Errorf("turnError(%v) = %v, want %v", tt.ev.Outcome, got, tt.want)
		}
	}
}
