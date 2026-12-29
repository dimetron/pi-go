package agent

import (
	"context"
	"errors"
	"iter"

	"google.golang.org/adk/v2/session"
)

// ErrEmptyTurn reports a turn that ended with no text and no tool calls, even
// after one retry. Without it such a turn ends silently and looks like a hang.
var ErrEmptyTurn = errors.New("the model returned an empty response (no text and no tool calls), even after one retry")

// emptyTurnNudge is the user message sent to retry an empty turn once.
const emptyTurnNudge = "Your previous reply was empty. Please answer, or call a tool if more work is needed."

// turnTracker watches one run's events to tell whether it ended on a usable
// model reply.
type turnTracker struct {
	last   *session.Event // last non-partial event
	failed bool           // an error or provider-failure event was seen
}

func (t *turnTracker) observe(ev *session.Event) {
	if ev == nil {
		return
	}
	if ev.ErrorCode != "" {
		t.failed = true
	}
	if !ev.Partial {
		t.last = ev
	}
}

// empty reports whether the run ended on a model reply with no visible text
// and no tool call. A run that ended on a tool result is left alone: ADK lets
// a tool end the turn that way on purpose.
func (t *turnTracker) empty() bool {
	if t.failed {
		return false
	}
	if t.last == nil || t.last.Content == nil {
		return true
	}
	for _, p := range t.last.Content.Parts {
		switch {
		case p == nil:
		case p.FunctionResponse != nil, p.FunctionCall != nil:
			return false
		case p.Text != "" && !p.Thought:
			return false
		case p.InlineData != nil, p.FileData != nil, p.CodeExecutionResult != nil:
			return false
		}
	}
	return true
}

// withEmptyTurnRetry runs the turn and, if it ends empty, runs it once more
// with a nudge. A second empty ending yields ErrEmptyTurn.
func withEmptyTurnRetry(ctx context.Context, userMessage string, run func(msg string) iter.Seq2[*session.Event, error]) iter.Seq2[*session.Event, error] {
	return func(yield func(*session.Event, error) bool) {
		msg := userMessage
		for attempt := 0; attempt < 2; attempt++ {
			var tr turnTracker
			for ev, err := range run(msg) {
				if err != nil {
					tr.failed = true
				}
				tr.observe(ev)
				if !yield(ev, err) {
					return
				}
			}
			if !tr.empty() || ctx.Err() != nil {
				return
			}
			msg = emptyTurnNudge
		}
		_ = yield(nil, ErrEmptyTurn)
	}
}
