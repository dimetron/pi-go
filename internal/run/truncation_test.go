package run_test

import (
	"strings"
	"testing"

	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// A reply cut off at the output limit runs no call, keeps its text and finish
// reason, and the session continues once.
func TestTruncatedReplyExecutesNoCallAndContinuesOnce(t *testing.T) {
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Cut("partial answ", "work", "a"), runtest.Reply("the rest")),
		tools: []tool.Tool{rec.Tool(t, "work")},
	})
	r.run("go")
	if len(rec.Ran) != 0 {
		t.Fatalf("a cut-off call was executed: %v", rec.Ran)
	}
	if r.outcome() != run.OutcomeDone || r.finalText() != "the rest" {
		t.Fatalf("outcome %v text %q kinds %v", r.outcome(), r.finalText(), r.kinds())
	}
	if r.count(run.KindTruncated) != 1 || r.count(run.KindBoundary) != 1 {
		t.Errorf("kinds %v", r.kinds())
	}
	reqs := r.agent.Model.Requests()
	if len(reqs) != 2 || !contains(reqs[1], "cut off at the output limit") {
		t.Fatalf("the continue prompt did not reach the model: %v", reqs)
	}
	// The persisted reply keeps the text, the finish reason, and holds no call.
	var cut []*genai.Part
	for _, ev := range r.agent.Events(t) {
		if ev.FinishReason == genai.FinishReasonMaxTokens {
			cut = ev.Content.Parts
		}
	}
	if cut == nil || cut[0].Text != "partial answ" {
		t.Fatalf("persisted truncated reply = %+v", cut)
	}
	for _, p := range cut {
		if p.FunctionCall != nil {
			t.Error("the persisted reply still holds a call")
		}
	}
}

func TestTruncatedTwiceStopsInsteadOfLooping(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Cut("one", "", ""), runtest.Cut("two", "", ""), runtest.Reply("never"))})
	r.run("go")
	if r.outcome() != run.OutcomeTruncated || r.agent.Model.Calls() != 2 {
		t.Fatalf("outcome %v, model calls %d", r.outcome(), r.agent.Model.Calls())
	}
	if r.count(run.KindTruncated) != 2 {
		t.Errorf("truncated notices = %d", r.count(run.KindTruncated))
	}
}

// Streamed deltas already reached the adapter. The aggregate with the added note
// is then skipped by StreamDedup, so the text is shown once and the notice, not
// the aggregate, is what tells the user it was cut off.
func TestTruncatedReplyIsRenderedOnceThroughStreamDedup(t *testing.T) {
	r := newRig(t, rigOpts{steps: runtest.Script(runtest.Cut("partial answ", "work", "a"), runtest.Reply("tail"))})
	r.run("go")
	var dedup agent.StreamDedup
	var shown strings.Builder
	for _, e := range r.snapshot() {
		if e.Kind != run.KindEvent || e.Session.Content == nil {
			continue
		}
		dedup.BeginEvent(e.Session)
		for _, p := range e.Session.Content.Parts {
			if p.Text != "" && !dedup.SkipText(e.Session) {
				shown.WriteString(p.Text)
			}
		}
	}
	if got := shown.String(); strings.Count(got, "partial answ") != 1 {
		t.Errorf("rendered text %q shows the cut text %d times", got, strings.Count(got, "partial answ"))
	}
}

// A front end that renders both the events and the notices must show a cut-off
// once: the note stays in the history for the model but is not forwarded.
func TestTruncationNoteIsNotForwardedToFrontEnds(t *testing.T) {
	rec := &runtest.Recorder{}
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Cut("partial answ", "work", "a"), runtest.Reply("the rest")),
		tools: []tool.Tool{rec.Tool(t, "work")},
	})
	r.run("go")
	for _, e := range r.snapshot() {
		if e.Kind != run.KindEvent || e.Session.Content == nil {
			continue
		}
		for _, p := range e.Session.Content.Parts {
			if strings.Contains(p.Text, "its tool call was not executed") {
				t.Errorf("the note was forwarded to the front end: %q", p.Text)
			}
		}
	}
	if r.count(run.KindTruncated) != 1 {
		t.Errorf("notices = %d, want 1", r.count(run.KindTruncated))
	}
	inHistory := false
	for _, ev := range r.agent.Events(t) {
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			inHistory = inHistory || strings.Contains(p.Text, "its tool call was not executed")
		}
	}
	if !inHistory {
		t.Error("the model's history lost the note")
	}
}
