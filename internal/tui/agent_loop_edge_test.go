package tui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/provider"
	agentrun "github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
	"github.com/dimetron/pi-go/internal/tools"
)

func TestWithoutMentionsStripsTheAnnotation(t *testing.T) {
	prompt := promptWithMentions("explain this", []string{"main.go"})
	if prompt == "explain this" {
		t.Fatal("fixture: promptWithMentions added nothing")
	}
	if got := withoutMentions(prompt); got != "explain this" {
		t.Errorf("withoutMentions = %q", got)
	}
	if got := withoutMentions("plain"); got != "plain" {
		t.Errorf("plain text changed: %q", got)
	}
}

// An input the session took up mid-turn is shown as a user message followed by a
// fresh assistant slot, and the stream is cleared.
func TestHandleAgentInputOpensANewExchange(t *testing.T) {
	m := newTestModel(t)
	m.chatModel.Streaming, m.chatModel.Thinking, m.chatModel.Scroll = "half", "hm", 4
	m.agentCh = make(chan agentMsg)
	before := len(m.chatModel.Messages)
	m.handleAgentInput(agentInputMsg{text: "and also this"})
	msgs := m.chatModel.Messages[before:]
	if len(msgs) != 2 || msgs[0].role != "user" || msgs[0].content != "and also this" || msgs[1].role != "assistant" {
		t.Fatalf("messages = %+v", msgs)
	}
	if m.chatModel.Streaming != "" || m.chatModel.Thinking != "" || m.chatModel.Scroll != 0 {
		t.Error("the stream was not reset for the new exchange")
	}
}

func TestToolResultOfTheTodoToolUpdatesTheList(t *testing.T) {
	m := newTestModel(t)
	out, err := json.Marshal(tools.TodoOutput{Todos: []tools.TodoItem{{Content: "write tests", Status: tools.TodoInProgress}}, InProg: 1})
	if err != nil {
		t.Fatal(err)
	}
	m.handleAgentToolResult(agentToolResultMsg{name: tools.TodoToolName, content: string(out)})
	if len(m.todos) != 1 || m.todos[0].Content != "write tests" {
		t.Fatalf("todos = %+v", m.todos)
	}
	// A failed call must not wipe the list.
	m.handleAgentToolResult(agentToolResultMsg{name: tools.TodoToolName, content: `{"error":"bad input"}`})
	if len(m.todos) != 1 {
		t.Errorf("an error result wiped the list: %+v", m.todos)
	}
}

func TestFinishWarningTexts(t *testing.T) {
	ev := func(fr genai.FinishReason, raw, details string) *session.Event {
		e := &session.Event{}
		e.FinishReason = fr
		e.CustomMetadata = map[string]any{provider.MetaStopReason: raw, provider.MetaStopDetails: details}
		return e
	}
	cases := []struct {
		name string
		ev   *session.Event
		want string // substring, "" for no warning
	}{
		{"nil", nil, ""},
		{"normal stop", ev(genai.FinishReasonStop, "", ""), ""},
		{"pause", ev(genai.FinishReasonContinuation, "", ""), "pause_turn"},
		{"schema", ev(genai.FinishReasonMalformedResponse, "bad_json", ""), "schema (bad_json)"},
		{"unknown reason", ev(genai.FinishReasonOther, "weird", "see docs"), "unrecognized reason: weird. see docs"},
		{"other without reason", ev(genai.FinishReasonOther, "", ""), ""},
	}
	for _, c := range cases {
		got := finishWarning(c.ev)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: finishWarning = %q, want %q", c.name, got, c.want)
		}
	}
	partial := ev(genai.FinishReasonContinuation, "", "")
	partial.Partial = true
	if finishWarning(partial) != "" {
		t.Error("a partial event warned")
	}
}

// steerPrompt reports why a steer was refused instead of dropping it silently.
func TestSteerPromptReportsRefusals(t *testing.T) {
	m, _ := steerModel(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("x"))})
	sess := m.runSession()
	if sess == nil {
		t.Fatal("no run session")
	}
	m.steerPrompt("   ", nil) // empty after trim: the session refuses it
	if !strings.Contains(m.flash, "Could not steer") {
		t.Errorf("flash = %q", m.flash)
	}
	sess.Stop(agentrun.StopShutdown)
	<-sess.Done()
	m.flash = ""
	m.steerPrompt("late", nil)
	if !strings.Contains(m.flash, "Could not steer") {
		t.Errorf("closed session: flash = %q", m.flash)
	}
}

// A turn that cannot be submitted ends with the error rather than hanging.
func TestRunAgentLoopReportsASubmitFailure(t *testing.T) {
	m, _ := steerModel(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("x"))})
	run := m.agentRun()
	run.sess.Stop(agentrun.StopShutdown)
	<-run.sess.Done()
	ch := make(chan agentMsg, 16)
	go m.runAgentLoop(context.Background(), "hello", ch, run)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				t.Fatal("channel closed without a done message")
			}
			if d, isDone := msg.(agentDoneMsg); isDone {
				if d.err == nil {
					t.Fatal("a refused submit ended the turn cleanly")
				}
				return
			}
		case <-deadline:
			t.Fatal("no done message")
		}
	}
}

// Canceling the turn's context ends it as canceled, whether the model was still
// working or the session already had nothing left.
func TestRunAgentLoopCancelEndsAsCanceled(t *testing.T) {
	m, _ := steerModel(t, runtest.Fault{Steps: runtest.Script(runtest.After(30*time.Second, runtest.Reply("never")))})
	run := m.agentRun()
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan agentMsg, 16)
	go m.runAgentLoop(ctx, "slow", ch, run)
	time.Sleep(50 * time.Millisecond)
	cancel()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				t.Fatal("channel closed without a done message")
			}
			if d, isDone := msg.(agentDoneMsg); isDone {
				if d.err == nil || !strings.Contains(d.err.Error(), "canceled") {
					t.Fatalf("done err = %v, want context canceled", d.err)
				}
				return
			}
		case <-deadline:
			t.Fatal("canceling did not end the turn")
		}
	}
}

// A steer that arrives while the model is already writing its last reply finds
// no next step: the session runs it as the next input, and the same turn's
// channel carries both answers before it ends.
func TestSteerAfterTheLastStepRunsAsTheNextInput(t *testing.T) {
	m, rig := steerModel(t, runtest.Fault{
		Steps: runtest.Script(runtest.After(300*time.Millisecond, runtest.Reply("first answer")), runtest.Reply("second answer")),
	})
	m.agentCh = make(chan agentMsg, 64)
	run := m.agentRun()
	go m.runAgentLoop(context.Background(), "start", m.agentCh, run)
	m.running = true
	for rig.Model.Calls() == 0 {
		time.Sleep(time.Millisecond)
	}
	if _, cmd := m.steerPrompt("one more thing", nil); cmd != nil {
		t.Fatal("steer returned a command")
	}
	var text strings.Builder
	var inputs []string
	deadline := time.After(20 * time.Second)
	for done := false; !done; {
		select {
		case msg, ok := <-m.agentCh:
			if !ok {
				done = true
				break
			}
			switch v := msg.(type) {
			case agentTextMsg:
				text.WriteString(v.text)
			case agentInputMsg:
				inputs = append(inputs, v.text)
			case agentDoneMsg:
				if v.err != nil {
					t.Fatalf("turn failed: %v", v.err)
				}
			}
		case <-deadline:
			t.Fatal("the turn never ended")
		}
	}
	if len(inputs) != 1 || inputs[0] != "one more thing" {
		t.Errorf("announced inputs = %q, want the steer exactly once", inputs)
	}
	if !strings.Contains(text.String(), "first answer") || !strings.Contains(text.String(), "second answer") {
		t.Errorf("text = %q, want both answers", text.String())
	}
}

// A model failure ends the turn with its error instead of a clean finish.
func TestRunAgentLoopReportsAFailedTurn(t *testing.T) {
	m, _ := steerModel(t, runtest.Fault{Steps: runtest.Script(runtest.Fail(errors.New("provider exploded")))})
	run := m.agentRun()
	ch := make(chan agentMsg, 64)
	go m.runAgentLoop(context.Background(), "go", ch, run)
	deadline := time.After(20 * time.Second)
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				t.Fatal("closed without a done message")
			}
			if d, isDone := msg.(agentDoneMsg); isDone {
				if d.err == nil || !strings.Contains(d.err.Error(), "provider exploded") {
					t.Fatalf("done err = %v", d.err)
				}
				return
			}
		case <-deadline:
			t.Fatal("no done message")
		}
	}
}
