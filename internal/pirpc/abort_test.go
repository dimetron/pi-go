package pirpc

import (
	"context"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
)

// slowStopLLM ignores cancellation until released, like a tool that takes a
// while to die.
type slowStopLLM struct{ entered, release chan struct{} }

func (m *slowStopLLM) Name() string                        { return "slow-stop" }
func (m *slowStopLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }
func (m *slowStopLLM) GenerateContent(ctx context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		select {
		case m.entered <- struct{}{}:
			<-m.release
			yield(nil, ctx.Err())
		default:
			yield(textResponse("answer to B"), nil)
		}
	}
}

// A prompt accepted while an aborted turn is still winding down gets its own
// start, answer and settle; one queued before the abort is only settled.
func TestPromptAcceptedDuringAbortIsNotDropped(t *testing.T) {
	llm := &slowStopLLM{entered: make(chan struct{}, 1), release: make(chan struct{})}
	s, out := newTurnServer(t, llm)
	ctx := context.Background()
	s.dispatch(ctx, command{Type: "prompt", ID: "a", Message: "A"})
	for len(llm.entered) == 0 {
		time.Sleep(time.Millisecond)
	}
	s.dispatch(ctx, command{Type: "prompt", ID: "q", Message: "queued"})
	s.dispatch(ctx, command{Type: "abort", ID: "x"})
	s.dispatch(ctx, command{Type: "prompt", ID: "b", Message: "B"})
	close(llm.release)

	deadline := time.Now().Add(15 * time.Second)
	for countType(decodeLines(t, out.String()), "agent_settled") < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("settles: %v", eventTypes(decodeLines(t, out.String())))
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.close()
	events := decodeLines(t, out.String())
	var turns []string
	for _, typ := range eventTypes(events) {
		if strings.HasPrefix(typ, "agent_") && typ != "agent_end" {
			turns = append(turns, typ)
		}
	}
	want := []string{"agent_start", "agent_settled", "agent_settled", "agent_start", "agent_settled"}
	if !slices.Equal(turns, want) {
		t.Errorf("turns = %v, want %v", turns, want)
	}
	if got := strings.Join(assistantDeltas(events, "text_delta"), ""); !strings.Contains(got, "answer to B") {
		t.Errorf("B's answer is missing: %q", got)
	}
}
