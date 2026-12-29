package agent

import (
	"context"
	"errors"
	"iter"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func modelEv(partial bool, parts ...*genai.Part) *session.Event {
	return &session.Event{LLMResponse: model.LLMResponse{
		Partial: partial,
		Content: &genai.Content{Role: "model", Parts: parts},
	}}
}

func scripted(runs ...[]*session.Event) (func(string) iter.Seq2[*session.Event, error], *[]string) {
	var msgs []string
	return func(msg string) iter.Seq2[*session.Event, error] {
		i := len(msgs)
		msgs = append(msgs, msg)
		return func(yield func(*session.Event, error) bool) {
			for _, ev := range runs[i] {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}, &msgs
}

func drain(seq iter.Seq2[*session.Event, error]) (n int, err error) {
	for ev, e := range seq {
		if e != nil {
			err = e
		}
		if ev != nil {
			n++
		}
	}
	return
}

func TestEmptyTurnRetriesOnceThenSurfaces(t *testing.T) {
	empty := []*session.Event{modelEv(false)}
	run, msgs := scripted(empty, empty)
	_, err := drain(withEmptyTurnRetry(context.Background(), "hi", run))
	if !errors.Is(err, ErrEmptyTurn) {
		t.Fatalf("err = %v, want ErrEmptyTurn", err)
	}
	if len(*msgs) != 2 || (*msgs)[0] != "hi" || (*msgs)[1] != emptyTurnNudge {
		t.Errorf("messages = %q, want the prompt then the nudge", *msgs)
	}
}

func TestEmptyTurnRetrySucceeds(t *testing.T) {
	run, msgs := scripted(
		[]*session.Event{modelEv(true, &genai.Part{Text: "x"}), modelEv(false, &genai.Part{Text: "thinking", Thought: true})},
		[]*session.Event{modelEv(false, &genai.Part{Text: "answer"})},
	)
	if _, err := drain(withEmptyTurnRetry(context.Background(), "hi", run)); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(*msgs) != 2 {
		t.Errorf("runs = %d, want 2", len(*msgs))
	}
}

func TestNonEmptyTurnsAreNotRetried(t *testing.T) {
	for name, final := range map[string]*session.Event{
		"text":     modelEv(false, &genai.Part{Text: "done"}),
		"toolcall": modelEv(false, genai.NewPartFromFunctionCall("bash", map[string]any{})),
		"toolresp": modelEv(false, genai.NewPartFromFunctionResponse("bash", map[string]any{})),
	} {
		t.Run(name, func(t *testing.T) {
			run, msgs := scripted([]*session.Event{final})
			if _, err := drain(withEmptyTurnRetry(context.Background(), "hi", run)); err != nil {
				t.Fatal(err)
			}
			if len(*msgs) != 1 {
				t.Errorf("runs = %d, want 1", len(*msgs))
			}
		})
	}
}

func TestProviderFailureIsNotAnEmptyTurn(t *testing.T) {
	failed := modelEv(false)
	failed.ErrorCode = "STREAM_ERROR"
	run, msgs := scripted([]*session.Event{failed})
	if _, err := drain(withEmptyTurnRetry(context.Background(), "hi", run)); err != nil {
		t.Fatal(err)
	}
	if len(*msgs) != 1 {
		t.Errorf("runs = %d, want 1 (the failure is surfaced by EventError)", len(*msgs))
	}
}
