package run_test

import (
	"context"
	"testing"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// checkRig runs one input whose end check returns the given prompts in turn.
func checkRig(t *testing.T, o rigOpts, prompts ...string) (*rig, *int) {
	t.Helper()
	calls := 0
	o.endCheck = func() run.EndCheck {
		return func(context.Context, run.Answer) (string, string) {
			calls++
			if calls <= len(prompts) {
				return prompts[calls-1], "sent back"
			}
			return "", ""
		}
	}
	r := newRig(t, o)
	r.run("go")
	return r, &calls
}

func TestEndCheckSendsTheModelBack(t *testing.T) {
	r, calls := checkRig(t, rigOpts{steps: runtest.Script(runtest.Reply("done"), runtest.Reply("really done"))}, "check again")
	if r.outcome() != run.OutcomeDone || r.finalText() != "really done" || *calls != 2 {
		t.Fatalf("outcome %v text %q calls %d", r.outcome(), r.finalText(), *calls)
	}
	if r.count(run.KindChecked) != 1 || r.count(run.KindTurnEnd) != 1 {
		t.Errorf("kinds = %v", r.kinds())
	}
	reqs := r.agent.Model.Requests()
	if !contains(reqs[len(reqs)-1], "check again") {
		t.Error("the check's prompt did not reach the model")
	}
}

// The answer was already given, so silence after a check is not an empty turn.
func TestSilenceAfterEndCheckIsDone(t *testing.T) {
	r, _ := checkRig(t, rigOpts{steps: runtest.Script(runtest.Reply("done"), runtest.Empty())}, "check again")
	if r.outcome() != run.OutcomeDone || r.count(run.KindEmpty) != 0 || r.agent.Model.Calls() != 2 {
		t.Fatalf("outcome %v kinds %v calls %d", r.outcome(), r.kinds(), r.agent.Model.Calls())
	}
}

func TestEndCheckOnlyRunsOnAnAnswer(t *testing.T) {
	r, calls := checkRig(t, rigOpts{steps: runtest.Script(runtest.Refusal())}, "check again")
	if r.outcome() != run.OutcomeRefused || *calls != 0 {
		t.Fatalf("outcome %v calls %d", r.outcome(), *calls)
	}
}

func TestStopDuringEndCheck(t *testing.T) {
	started := make(chan struct{})
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Reply("done")), endCheck: func() run.EndCheck {
		return func(ctx context.Context, _ run.Answer) (string, string) {
			close(started)
			<-ctx.Done()
			return "keep going", ""
		}
	}})
	r.submit("go")
	<-started
	r.sess.Stop(run.StopUser)
	r.waitEnd(1)
	if r.outcome() != run.OutcomeStopped || r.agent.Model.Calls() != 1 {
		t.Fatalf("outcome %v calls %d", r.outcome(), r.agent.Model.Calls())
	}
}
