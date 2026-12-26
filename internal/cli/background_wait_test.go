package cli

import (
	"context"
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

	// Nothing running, nothing queued: the run is over.
	if follows, note := o.more(context.Background()); follows || note != "" {
		t.Fatalf("idle session: follows=%v note=%q", follows, note)
	}
	// A delivered result queues a follow-up: another turn follows.
	if err := run.BackgroundSink(o.sess).DeliverBackground(tools.BackgroundResult{Handle: "bg-1",
		Result: tools.AgentResult{Agent: "explore", Status: tools.StatusAnswered, Result: "ok"}}); err != nil {
		t.Fatal(err)
	}
	if follows, _ := o.more(context.Background()); !follows {
		t.Fatal("a delivered background result must run as a follow-up turn")
	}
	untilTurnEnd(t, o)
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
