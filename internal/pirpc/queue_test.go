package pirpc

import (
	"context"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// gatedLLM holds its first call until released and records every user text it
// has been shown, so a test can see which queued steers reached the model.
type gatedLLM struct {
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	calls   int
	seen    []string
}

func newGatedLLM() *gatedLLM {
	return &gatedLLM{entered: make(chan struct{}, 8), release: make(chan struct{})}
}

func (m *gatedLLM) Name() string                        { return "gated" }
func (m *gatedLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func (m *gatedLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	m.mu.Lock()
	first := m.calls == 0
	m.calls++
	for _, c := range req.Contents {
		for _, p := range c.Parts {
			if c.Role == genai.RoleUser && p.Text != "" {
				m.seen = append(m.seen, p.Text)
			}
		}
	}
	m.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if first {
			m.entered <- struct{}{}
			select {
			case <-m.release:
			case <-ctx.Done():
				yield(nil, ctx.Err())
				return
			}
		}
		yield(textResponse("ok"), nil)
	}
}

func (m *gatedLLM) sawAll(texts ...string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	joined := strings.Join(m.seen, "\n")
	for _, s := range texts {
		if !strings.Contains(joined, s) {
			return false
		}
	}
	return true
}

func countType(events []map[string]any, typ string) int {
	n := 0
	for _, ev := range eventTypes(events) {
		if ev == typ {
			n++
		}
	}
	return n
}

func responseError(t *testing.T, events []map[string]any, id string) string {
	t.Helper()
	for _, ev := range events {
		if ev["type"] == "response" && ev["id"] == id {
			s, _ := ev["error"].(string)
			return s
		}
	}
	t.Fatalf("no response for id %q in %v", id, events)
	return ""
}

func TestEmptyMessageIsRejected(t *testing.T) {
	for _, typ := range []string{"prompt", "follow_up", "steer"} {
		t.Run(typ, func(t *testing.T) {
			s, out := newTurnServer(t, &scriptedLLM{script: func(int) ([]*adkmodel.LLMResponse, error) {
				t.Error("model reached for an empty message")
				return nil, nil
			}})
			s.dispatch(context.Background(), command{Type: typ, ID: "e"})
			if got := responseError(t, decodeLines(t, out.String()), "e"); got != "message is required" {
				t.Errorf("error = %q", got)
			}
		})
	}
}

// A steer with nothing running becomes a turn of its own.
func TestSteerWhenIdleStartsATurn(t *testing.T) {
	llm := newGatedLLM()
	close(llm.release)
	s, out := newTurnServer(t, llm)
	s.dispatch(context.Background(), command{Type: "steer", ID: "s", Message: "redirect"})
	events := out.waitForType(t, "agent_settled")
	s.close()
	if countType(events, "agent_start") != 1 || !llm.sawAll("redirect") {
		t.Errorf("idle steer did not run as a turn: %v seen=%v", eventTypes(events), llm.seen)
	}
}

// In one-at-a-time mode a second steer is held until the first reached the
// model; both must arrive, in order, and every turn the server opened settles.
func TestSteersAreHeldOneAtATime(t *testing.T) {
	llm := newGatedLLM()
	s, out := newTurnServer(t, llm)
	ctx := context.Background()
	s.dispatch(ctx, command{Type: "set_steering_mode", ID: "m", Mode: modeOneAtATime})
	s.dispatch(ctx, command{Type: "prompt", ID: "p", Message: "first"})
	<-llm.entered
	s.dispatch(ctx, command{Type: "steer", ID: "s1", Message: "steer-one"})
	s.dispatch(ctx, command{Type: "steer", ID: "s2", Message: "steer-two"})
	s.mu.Lock()
	held := len(s.steerQ)
	s.mu.Unlock()
	if held != 1 {
		t.Fatalf("held steers = %d, want 1 queued behind the one in flight", held)
	}
	close(llm.release)
	deadline := time.Now().Add(15 * time.Second)
	for !llm.sawAll("steer-one", "steer-two") {
		if time.Now().After(deadline) {
			t.Fatalf("model never saw both steers: %v", llm.seen)
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.awaitSettled()
	s.close()
	events := decodeLines(t, out.String())
	if starts, settled := countType(events, "agent_start"), countType(events, "agent_settled"); starts != settled || starts < 1 {
		t.Errorf("agent_start=%d agent_settled=%d: every turn must settle", starts, settled)
	}
}

// Abort drops what is queued behind the running turn, and each dropped prompt
// still settles so the client is never left waiting.
func TestAbortSettlesQueuedPrompts(t *testing.T) {
	llm := newGatedLLM()
	s, out := newTurnServer(t, llm)
	ctx := context.Background()
	s.dispatch(ctx, command{Type: "prompt", ID: "p1", Message: "running"})
	<-llm.entered
	s.dispatch(ctx, command{Type: "prompt", ID: "p2", Message: "queued"})
	s.dispatch(ctx, command{Type: "abort", ID: "a"})
	deadline := time.Now().Add(15 * time.Second)
	for countType(decodeLines(t, out.String()), "agent_settled") < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("settles = %v", eventTypes(decodeLines(t, out.String())))
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.close()
	if llm.sawAll("queued") {
		t.Error("a prompt dropped by abort reached the model")
	}
}

func TestQueueModesAndUnknownCommands(t *testing.T) {
	s, out := newTurnServer(t, newGatedLLM())
	ctx := context.Background()
	s.dispatch(ctx, command{Type: "set_follow_up_mode", ID: "f", Mode: modeOneAtATime})
	s.dispatch(ctx, command{Type: "set_steering_mode", ID: "bad", Mode: "sideways"})
	s.dispatch(ctx, command{Type: "bogus", ID: "u"})
	events := decodeLines(t, out.String())
	if s.followUpMode != modeOneAtATime {
		t.Errorf("follow-up mode = %q", s.followUpMode)
	}
	if !strings.Contains(responseError(t, events, "bad"), "mode must be") {
		t.Error("an invalid mode was accepted")
	}
	if !strings.Contains(responseError(t, events, "u"), "unknown command") {
		t.Error("an unknown command was accepted")
	}
}

func rigServer(t *testing.T, f runtest.Fault, closeSession bool) (*Server, *syncBuf, *runtest.Rig) {
	t.Helper()
	rig := runtest.NewRig(t, f)
	sess, err := rig.Deps.NewSession(rig.Agent, rig.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if closeSession {
		sess.Stop(run.StopShutdown)
		<-sess.Done()
	}
	out := &syncBuf{}
	s := NewServer(Config{Agent: rig.Agent, SessionID: rig.SessionID, Session: sess, Out: out})
	t.Cleanup(func() { s.close(); sess.Shutdown(run.ShutdownWait) })
	return s, out, rig
}

// In one-at-a-time mode the second steer waits until the first reached the model
// (the session's KindSteered), then goes in: both arrive, in order, at
// successive steps of the same turn.
func TestHeldSteersReachSuccessiveSteps(t *testing.T) {
	s, out, rig := rigServer(t, runtest.Fault{
		Tool: "read",
		Steps: runtest.Script(
			runtest.After(400*time.Millisecond, runtest.Call("read", "a")),
			runtest.Call("read", "b"),
			runtest.Reply("done")),
	}, false)
	ctx := context.Background()
	s.dispatch(ctx, command{Type: "set_steering_mode", ID: "m", Mode: modeOneAtATime})
	s.dispatch(ctx, command{Type: "prompt", ID: "p", Message: "start"})
	for rig.Model.Calls() == 0 {
		time.Sleep(time.Millisecond)
	}
	s.dispatch(ctx, command{Type: "steer", ID: "s1", Message: "steer-one"})
	s.dispatch(ctx, command{Type: "steer", ID: "s2", Message: "steer-two"})
	s.mu.Lock()
	held := len(s.steerQ)
	s.mu.Unlock()
	if held != 1 {
		t.Fatalf("held = %d, want the second steer queued", held)
	}
	events := out.waitForType(t, "agent_settled")
	s.awaitSettled()
	reqs := rig.Model.Requests()
	last := reqs[len(reqs)-1]
	one, two := runtest.Count(last, "user:text:steer-one"), runtest.Count(last, "user:text:steer-two")
	if one != 1 || two != 1 {
		t.Fatalf("last request has steer-one x%d, steer-two x%d: %v", one, two, last)
	}
	if n := countType(decodeLines(t, out.String()), "agent_start"); n != 1 {
		t.Errorf("agent_start = %d, want the steers to join the one turn (events %v)", n, eventTypes(events))
	}
}

// A steer that finds no next step is sent again as a follow-up once the turn is
// over, so it is not lost.
func TestUnreachedSteerRunsAsFollowUp(t *testing.T) {
	s, out, rig := rigServer(t, runtest.Fault{
		Steps: runtest.Script(runtest.After(300*time.Millisecond, runtest.Reply("first")), runtest.Reply("second")),
	}, false)
	ctx := context.Background()
	s.dispatch(ctx, command{Type: "set_steering_mode", ID: "m", Mode: modeOneAtATime})
	s.dispatch(ctx, command{Type: "prompt", ID: "p", Message: "start"})
	for rig.Model.Calls() == 0 {
		time.Sleep(time.Millisecond)
	}
	s.dispatch(ctx, command{Type: "steer", ID: "s1", Message: "late-one"})
	s.dispatch(ctx, command{Type: "steer", ID: "s2", Message: "late-two"})
	deadline := time.Now().Add(20 * time.Second)
	for countType(decodeLines(t, out.String()), "agent_settled") < 2 || rig.Model.Calls() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("events: %v", eventTypes(decodeLines(t, out.String())))
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.awaitSettled()
	reqs := rig.Model.Requests()
	seen := strings.Join(reqs[len(reqs)-1], "\n")
	if !strings.Contains(seen, "late-one") {
		t.Errorf("the unreached steer never ran:\n%s", seen)
	}
}

// With the session unable to take input, a prompt still settles (pi-acp waits on
// agent_settled) and shows the reason; a steer reports the error.
func TestRefusedInputStillSettles(t *testing.T) {
	s, out, _ := rigServer(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("x"))}, true)
	ctx := context.Background()
	s.dispatch(ctx, command{Type: "prompt", ID: "p", Message: "hello"})
	events := decodeLines(t, out.String())
	types := eventTypes(events)
	if countType(events, "agent_start") != 1 || types[len(types)-1] != "agent_settled" {
		t.Fatalf("refused prompt events = %v", types)
	}
	if !strings.Contains(out.String(), "closed") {
		t.Errorf("the refusal reason was not shown: %s", out.String())
	}
	s.dispatch(ctx, command{Type: "steer", ID: "s", Message: "redirect"})
	if !strings.Contains(out.String(), "Error") && !strings.Contains(out.String(), "closed") {
		t.Errorf("a refused steer was silent: %s", out.String())
	}
	s.mu.Lock()
	pending := s.submitted - s.ended
	s.mu.Unlock()
	if pending > 1 {
		t.Errorf("refused inputs left %d unsettled turns counted", pending)
	}
}

// A server with no session id cannot build a session; the prompt still settles.
func TestPromptWithoutSessionIDSettles(t *testing.T) {
	out := &syncBuf{}
	ts, _ := newTurnServer(t, newGatedLLM())
	s := NewServer(Config{Agent: ts.agent, SessionID: "", Out: out})
	s.dispatch(context.Background(), command{Type: "prompt", ID: "p", Message: "hi"})
	events := decodeLines(t, out.String())
	types := eventTypes(events)
	if types[len(types)-1] != "agent_settled" || !strings.Contains(out.String(), "starting run session") {
		t.Errorf("events = %v\n%s", types, out.String())
	}
	s.dispatch(context.Background(), command{Type: "steer", ID: "s", Message: "x"})
	s.dispatch(context.Background(), command{Type: "abort", ID: "a"})
}
