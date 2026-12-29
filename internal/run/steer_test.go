package run_test

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A steer sent during a slow tool reaches the next model request, once, and the
// tool finishes.
func TestSteerDuringSlowToolReachesTheNextStep(t *testing.T) {
	const steer = "STEER: use tabs"
	rec := &runtest.Recorder{Hold: 300 * time.Millisecond}
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Call("work", "a"), runtest.Reply("done")),
		tools: []tool.Tool{rec.Tool(t, "work")},
	})
	r.submit("go")
	waitFor(t, "the tool to start", func() bool { return rec.Started() == 1 })
	if err := r.sess.Submit(run.Input{Text: steer}, run.Steer); err != nil {
		t.Fatal(err)
	}
	r.waitEnd(1)

	if r.outcome() != run.OutcomeDone {
		t.Fatalf("outcome %v", r.outcome())
	}
	if !slices.Equal(rec.Done, []string{"a"}) {
		t.Errorf("the running tool did not finish: %v", rec.Done)
	}
	want := "user:text:" + steer
	reqs := r.agent.Model.Requests()
	if len(reqs) != 2 {
		t.Fatalf("model calls = %d, want 2 (a steer must not add a run)", len(reqs))
	}
	if n := runtest.Count(reqs[0], want); n != 0 {
		t.Errorf("first request saw the steer %d times", n)
	}
	if n := runtest.Count(reqs[1], want); n != 1 {
		t.Errorf("second request holds the steer %d times, want 1", n)
	}
	texts := r.agent.Texts(t)
	wantOrder := []string{"user:text:go", "model:call:a", "user:resp:a", want, "model:text:done"}
	if !slices.Equal(texts, wantOrder) {
		t.Errorf("persisted order\n got %v\nwant %v", texts, wantOrder)
	}
	if r.count(run.KindSteered) != 1 {
		t.Errorf("steered notices = %d", r.count(run.KindSteered))
	}
}

// A steer that arrives while the final answer is being written has no next
// step; it runs as the next input, once.
func TestSteerAtTheFinalAnswerBecomesAFollowUp(t *testing.T) {
	for _, name := range []string{"with hub", "without hub"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, rigOpts{
				noHub: name == "without hub",
				steps: runtest.Script(runtest.After(250*time.Millisecond, runtest.Reply("one")), runtest.Reply("two")),
			})
			r.submit("first")
			waitFor(t, "the model call", func() bool { return r.agent.Model.Calls() == 1 })
			if err := r.sess.Submit(run.Input{Text: "late steer"}, run.Steer); err != nil {
				t.Fatal(err)
			}
			r.waitEnd(2)
			reqs := r.agent.Model.Requests()
			if len(reqs) != 2 || runtest.Count(reqs[1], "user:text:late steer") != 1 {
				t.Fatalf("requests = %v", reqs)
			}
			if r.finalText() != "two" {
				t.Errorf("final text = %q", r.finalText())
			}
		})
	}
}

// With nothing running, a steer starts an input like any other.
func TestSteerWhenIdleStartsAnInput(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Reply("hi"))})
	if err := r.sess.Submit(run.Input{Text: "hello"}, run.Steer); err != nil {
		t.Fatal(err)
	}
	r.waitEnd(1)
	if r.finalText() != "hi" {
		t.Errorf("final text = %q", r.finalText())
	}
}
