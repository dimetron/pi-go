package run_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

func TestSessionRunsAnInput(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Reply("hello"))})
	r.run("hi")
	if got := r.outcome(); got != run.OutcomeDone {
		t.Fatalf("outcome = %v", got)
	}
	if r.finalText() != "hello" {
		t.Errorf("final text = %q", r.finalText())
	}
	select {
	case <-r.sess.Idle():
	case <-time.After(5 * time.Second):
		t.Fatal("session never went idle")
	}
	// Streamed text arrives as a partial chunk and then as the aggregate; the
	// session forwards both and leaves de-duplication to the adapter.
	var partials int
	for _, e := range r.snapshot() {
		if e.Kind == run.KindEvent && e.Session.Partial {
			partials++
		}
	}
	if partials == 0 {
		t.Error("expected a partial chunk to be forwarded")
	}
}

func TestSubmitWhileBusyQueuesAFollowUp(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(
		runtest.After(150*time.Millisecond, runtest.Reply("first")), runtest.Reply("second"))})
	r.submit("one")
	r.submit("two") // arrives while "one" runs
	r.waitEnd(2)
	ends := r.turnEnds()
	if len(ends) != 2 || ends[0].Outcome != run.OutcomeDone || ends[1].Outcome != run.OutcomeDone {
		t.Fatalf("turn ends = %+v", ends)
	}
	if r.finalText() != "second" {
		t.Errorf("final text = %q, want second", r.finalText())
	}
	if n := r.agent.Model.Calls(); n != 2 {
		t.Errorf("model calls = %d, want 2 (one per input)", n)
	}
}

func TestSubscribeBuffersWhileDetached(t *testing.T) {
	ag := runtest.NewAgent(t, runtest.Options{Steps: runtest.Script(runtest.Reply("buffered"))})
	s, err := run.New(run.Config{Agent: ag, SessionID: ag.SessionID, Retry: fastRetry})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(s) })
	if err := s.Submit(run.Input{Text: "go"}, run.FollowUp); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Idle():
	case <-time.After(10 * time.Second):
		t.Fatal("not idle")
	}
	// Nobody was subscribed while it ran; the events are still delivered.
	ch, cancel := s.Subscribe()
	defer cancel()
	var kinds []run.Kind
	for ev := range ch {
		kinds = append(kinds, ev.Kind)
		if ev.Kind == run.KindTurnEnd {
			break
		}
	}
	if len(kinds) < 3 || kinds[0] != run.KindInput || kinds[len(kinds)-1] != run.KindTurnEnd {
		t.Fatalf("replayed kinds = %v", kinds)
	}
}

func TestStopCancelsAndKeepsSessionUsable(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(
		runtest.After(30*time.Second, runtest.Reply("never")), runtest.Reply("after stop"))})
	r.submit("slow")
	r.submit("queued") // must be dropped by Stop
	// Stop only once the first call is in the model: stopped any earlier, it
	// never takes its step, and "again" would get the 30s reply instead.
	waitFor(t, "the model to be reached", func() bool { return r.agent.Model.Calls() > 0 })
	r.sess.Stop(run.StopUser)
	r.waitEnd(1)
	if got := r.outcome(); got != run.OutcomeStopped {
		t.Fatalf("outcome = %v, want stopped", got)
	}
	select {
	case <-r.sess.Idle():
	case <-time.After(5 * time.Second):
		t.Fatal("not idle after Stop")
	}
	if r.count(run.KindTurnEnd) != 1 {
		t.Errorf("queued input ran after Stop: %v", r.kinds())
	}
	r.run("again")
	if r.finalText() != "after stop" {
		t.Errorf("final text = %q", r.finalText())
	}
}

func TestShutdownClosesSession(t *testing.T) {
	ag := runtest.NewAgent(t, runtest.Options{Steps: runtest.Script(runtest.Reply("x"))})
	s, _ := run.New(run.Config{Agent: ag, SessionID: ag.SessionID, Retry: fastRetry})
	ch, cancel := s.Subscribe()
	defer cancel()
	s.Stop(run.StopShutdown)
	<-s.Done()
	if err := s.Submit(run.Input{Text: "late"}, run.FollowUp); !errors.Is(err, run.ErrClosed) {
		t.Fatalf("Submit after shutdown = %v, want ErrClosed", err)
	}
	select {
	case _, ok := <-ch:
		if ok {
			// drain: a closed session may still hold events
			for range ch {
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber channel did not close")
	}
	if err := s.Submit(run.Input{Text: " "}, run.FollowUp); err == nil {
		t.Error("blank input accepted")
	}
}

func TestQueueIsBounded(t *testing.T) {
	ag := runtest.NewAgent(t, runtest.Options{Steps: runtest.Script(runtest.After(time.Minute, runtest.Reply("x")))})
	s, _ := run.New(run.Config{Agent: ag, SessionID: ag.SessionID, MaxQueue: 2, Retry: fastRetry})
	t.Cleanup(func() { shutdown(s) })
	var full bool
	for range 10 {
		if err := s.Submit(run.Input{Text: "x"}, run.FollowUp); errors.Is(err, run.ErrQueueFull) {
			full = true
		}
	}
	if !full {
		t.Error("queue never reported full")
	}
}

// Faults.

func TestTransientErrorIsRetried(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Fail(runtest.ErrTransient), runtest.Reply("recovered"))})
	r.run("go")
	if r.outcome() != run.OutcomeDone || r.finalText() != "recovered" {
		t.Fatalf("outcome %v text %q events %v", r.outcome(), r.finalText(), r.kinds())
	}
	if r.count(run.KindRetrying) == 0 {
		t.Error("no Retrying notice")
	}
}

func TestPersistentErrorEndsTheInput(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Fail(errors.New("invalid api key")))})
	r.run("go")
	te := r.turnEnds()[0]
	if te.Outcome != run.OutcomeError || te.Err == nil || !strings.Contains(te.Err.Error(), "invalid api key") {
		t.Fatalf("turn end = %+v", te)
	}
}

func TestOverflowCompactsAndResumesOnce(t *testing.T) {
	var compactions atomic.Int32
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Call("work", "a"), runtest.Fail(runtest.ErrOverflow), runtest.Reply("finished")),
		tools: []tool.Tool{rec.Tool(t, "work")},
		compact: func(_ context.Context, _ string) (string, error) {
			compactions.Add(1)
			return "Summarized 12 event(s)", nil
		},
	})
	r.run("big task")
	if got := r.outcome(); got != run.OutcomeDone {
		t.Fatalf("outcome = %v (%v)", got, r.turnEnds()[0].Err)
	}
	if compactions.Load() != 1 || r.count(run.KindCompacted) != 1 {
		t.Fatalf("compactions = %d, notices = %d", compactions.Load(), r.count(run.KindCompacted))
	}
	reqs := r.agent.Model.Requests()
	if last := reqs[len(reqs)-1]; !contains(last, "history was compacted") {
		t.Errorf("resume prompt missing from the last request: %v", last)
	}
}

func TestSecondOverflowInOneInputIsAnError(t *testing.T) {
	var compactions atomic.Int32
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Fail(runtest.ErrOverflow)),
		compact: func(_ context.Context, _ string) (string, error) {
			compactions.Add(1)
			return "ok", nil
		},
	})
	r.run("go")
	if r.outcome() != run.OutcomeError {
		t.Fatalf("outcome = %v", r.outcome())
	}
	if compactions.Load() != 1 {
		t.Errorf("compactions = %d, want exactly 1 per input", compactions.Load())
	}
}

func TestOverflowWithoutCompactorIsAnError(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Fail(runtest.ErrOverflow))})
	r.run("go")
	if r.outcome() != run.OutcomeError {
		t.Fatalf("outcome = %v", r.outcome())
	}
}

func TestRefusalIsReported(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Refusal())})
	r.run("go")
	if r.outcome() != run.OutcomeRefused || r.count(run.KindRefused) != 1 {
		t.Fatalf("outcome %v kinds %v", r.outcome(), r.kinds())
	}
}

func TestEmptyTurnIsReported(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Empty(), runtest.Empty())})
	r.run("go")
	if r.outcome() != run.OutcomeEmpty || r.count(run.KindEmpty) != 1 {
		t.Fatalf("outcome %v kinds %v", r.outcome(), r.kinds())
	}
	if n := r.agent.Model.Calls(); n != 2 {
		t.Errorf("model calls = %d, want the turn plus exactly one retry", n)
	}
}

// The run session retries an empty turn once, on the path production uses
// (Agent.RunWith), and the nudge reaches the model.
func TestEmptyTurnIsRetriedOnce(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Empty(), runtest.Reply("here is the answer"))})
	r.run("go")
	if r.outcome() != run.OutcomeDone || r.finalText() != "here is the answer" {
		t.Fatalf("outcome %v text %q kinds %v", r.outcome(), r.finalText(), r.kinds())
	}
	if r.count(run.KindEmpty) != 0 {
		t.Error("a recovered empty turn was reported as empty")
	}
	reqs := r.agent.Model.Requests()
	if len(reqs) != 2 || !contains(reqs[1], "Your previous reply was empty") {
		t.Errorf("requests = %d; nudge missing from the retry", len(reqs))
	}
}

// The retry is a model call like any other: it counts against the budget.
func TestEmptyRetryCountsAgainstTheStepBudget(t *testing.T) {
	r := newRig(t, rigOpts{maxSteps: 1, steps: runtest.Script(runtest.Empty(), runtest.Reply("late"))})
	r.run("go")
	if n := r.agent.Model.Calls(); n != 1 {
		t.Errorf("model calls = %d, want 1: the budget leaves no room for the retry", n)
	}
	if r.outcome() == run.OutcomeDone {
		t.Errorf("outcome %v: the retry ran past the budget", r.outcome())
	}
}

func TestLoopDetectorRecoversInEveryFrontEnd(t *testing.T) {
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Repeat(run.MaxRepeatToolCalls, runtest.Call("read", "x")), runtest.Reply("changed approach")),
		tools: []tool.Tool{rec.Tool(t, "read")},
	})
	r.run("go")
	if r.outcome() != run.OutcomeDone || r.finalText() != "changed approach" {
		t.Fatalf("outcome %v text %q kinds %v", r.outcome(), r.finalText(), r.kinds())
	}
	if r.count(run.KindRecovering) != 1 {
		t.Errorf("recovering notices = %d", r.count(run.KindRecovering))
	}
	reqs := r.agent.Model.Requests()
	if !contains(reqs[len(reqs)-1], "stopped automatically") {
		t.Error("the recovery prompt did not reach the model")
	}
}

func TestLoopDetectorGivesUpAfterTwoRecoveries(t *testing.T) {
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Call("read", "x")), // forever
		tools: []tool.Tool{rec.Tool(t, "read")},
	})
	r.run("go")
	te := r.turnEnds()[0]
	if te.Outcome != run.OutcomeLoop || te.Err == nil {
		t.Fatalf("turn end = %+v", te)
	}
	if r.count(run.KindRecovering) != run.MaxStuckRecoveries {
		t.Errorf("recoveries = %d", r.count(run.KindRecovering))
	}
	if want := run.MaxRepeatToolCalls * (1 + run.MaxStuckRecoveries); len(rec.Ran) > want {
		t.Errorf("tool ran %d times, bound is %d", len(rec.Ran), want)
	}
}
