package run_test

import (
	"strings"
	"testing"

	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// A model that always calls a tool stops at the budget with a final text.
func TestBudgetStopsAnEndlessToolLoop(t *testing.T) {
	const budget = 5
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		maxSteps: budget,
		steps:    runtest.Script(runtest.Call("work", "x")), // forever
		tools:    []tool.Tool{rec.Tool(t, "work")},
	})
	r.run("go")
	if r.outcome() != run.OutcomeBudget || r.count(run.KindBudgetExhausted) != 1 {
		t.Fatalf("outcome %v kinds %v", r.outcome(), r.kinds())
	}
	m := r.agent.Model
	if m.Calls() != budget {
		t.Errorf("model calls = %d, want exactly the budget %d", m.Calls(), budget)
	}
	if len(rec.Ran) != budget-1 {
		t.Errorf("tools ran %d times, want %d (the last step's call is dropped)", len(rec.Ran), budget-1)
	}
	decls := m.ToolDecls()
	if decls[0] == 0 || decls[budget-1] != 0 {
		t.Errorf("tool declarations per call = %v: the last step must offer none", decls)
	}
	if reqs := m.Requests(); !contains(reqs[budget-1], "step allowance") {
		t.Errorf("the last request has no report instruction: %v", reqs[budget-1])
	}
	if got := r.finalText(); !strings.Contains(got, "Step allowance") {
		t.Errorf("final text = %q, want a fallback message, never an empty reply", got)
	}
	// No call survives on the last reply, and the persisted copy agrees.
	evs := r.agent.Events(t)
	lastEv := evs[len(evs)-1]
	for _, p := range lastEv.Content.Parts {
		if p.FunctionCall != nil {
			t.Error("the last persisted reply still holds a call")
		}
	}
}

// Text the model wrote on the last step is kept and no fallback is added.
func TestBudgetKeepsTheModelsOwnReport(t *testing.T) {
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		maxSteps: 2,
		steps:    runtest.Script(runtest.Call("work", "a"), runtest.TextAndCall("Report: half done.", "work", "b")),
		tools:    []tool.Tool{rec.Tool(t, "work")},
	})
	r.run("go")
	if got := r.finalText(); got != "Report: half done." {
		t.Errorf("final text = %q", got)
	}
	if len(rec.Ran) != 1 {
		t.Errorf("tools ran %v, want only the first call", rec.Ran)
	}
}

// The allowance is per user input, not per session.
func TestBudgetIsPerUserInput(t *testing.T) {
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		maxSteps: 3,
		steps: runtest.Script(
			runtest.Call("work", "a"), runtest.Reply("one"),
			runtest.Call("work", "b"), runtest.Reply("two")),
		tools: []tool.Tool{rec.Tool(t, "work")},
	})
	r.run("first")
	r.run("second")
	for _, te := range r.turnEnds() {
		if te.Outcome != run.OutcomeDone {
			t.Fatalf("outcome %v", te.Outcome)
		}
	}
	if r.agent.Model.Calls() != 4 {
		t.Errorf("model calls = %d", r.agent.Model.Calls())
	}
}

// Recovery runs draw from the same allowance as the run that needed them.
func TestBudgetIsSharedWithRecoveryRuns(t *testing.T) {
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		maxSteps: run.MaxRepeatToolCalls + 2,
		steps: runtest.Script(
			runtest.Repeat(run.MaxRepeatToolCalls, runtest.Call("work", "x")),
			runtest.Call("work", "y"), runtest.Call("work", "z")),
		tools: []tool.Tool{rec.Tool(t, "work")},
	})
	r.run("go")
	if r.count(run.KindRecovering) != 1 {
		t.Fatalf("kinds %v", r.kinds())
	}
	if r.outcome() != run.OutcomeBudget {
		t.Errorf("outcome = %v, want budget", r.outcome())
	}
	if got, want := r.agent.Model.Calls(), run.MaxRepeatToolCalls+2; got != want {
		t.Errorf("model calls = %d, want %d", got, want)
	}
}

func TestUnlimitedBudget(t *testing.T) {
	rec := &runtest.Recorder{}
	steps := runtest.Script(
		runtest.Call("work", "a"), runtest.Call("work", "b"), runtest.Call("work", "c"), runtest.Reply("ok"))
	r := newRig(t, rigOpts{maxSteps: -1, steps: steps, tools: []tool.Tool{rec.Tool(t, "work")}})
	r.run("go")
	if r.outcome() != run.OutcomeDone {
		t.Fatalf("outcome = %v", r.outcome())
	}
}
