package jsonrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// A background result that finished between prompts goes in front of the next
// prompt, because each prompt's session ends with it.
func TestStreamRunPutsPromptPrefixInFront(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("ok"))})
	s := NewServer(Config{
		Agent:        rig.Agent,
		PromptPrefix: func(string) string { return "[Background subagent finished: handle bg-1]\n\n" },
		NewSession:   func(id string) (*run.Session, error) { return rig.Deps.NewSession(rig.Agent, id) },
	})
	var buf bytes.Buffer
	s.streamRun(context.Background(), json.NewEncoder(&buf), rig.SessionID, "what next?")
	reqs := rig.Model.Requests()
	if len(reqs) == 0 {
		t.Fatal("the model got no request")
	}
	last := strings.Join(reqs[len(reqs)-1], "\n")
	if !strings.Contains(last, "Background subagent finished: handle bg-1") || !strings.Contains(last, "what next?") {
		t.Errorf("request lacks the prefix or the prompt: %q", last)
	}
}

func streamTypes(t *testing.T, out string) []string {
	t.Helper()
	var types []string
	dec := json.NewDecoder(strings.NewReader(out))
	for dec.More() {
		var ev Event
		if err := dec.Decode(&ev); err != nil {
			t.Fatalf("decode: %v\n%s", err, out)
		}
		types = append(types, ev.Type)
	}
	return types
}

// A prompt whose session cannot be built, or that the session refuses, still
// ends its stream with message_end after an error event, so a client never waits.
func TestStreamRunReportsSessionFailures(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("ok"))})
	cases := map[string]struct {
		newSession func(string) (*run.Session, error)
		text       string
		wantErr    string
	}{
		"no session": {
			newSession: func(string) (*run.Session, error) { return nil, errors.New("no sessions today") },
			text:       "hi", wantErr: "no sessions today",
		},
		"refused input": {
			newSession: func(id string) (*run.Session, error) { return rig.Deps.NewSession(rig.Agent, id) },
			text:       "   ", wantErr: "empty",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := NewServer(Config{Agent: rig.Agent, NewSession: c.newSession})
			var buf bytes.Buffer
			s.streamRun(context.Background(), json.NewEncoder(&buf), rig.SessionID, c.text)
			types := streamTypes(t, buf.String())
			if len(types) != 2 || types[0] != "error" || types[1] != "message_end" {
				t.Fatalf("types = %v\n%s", types, buf.String())
			}
			if !strings.Contains(strings.ToLower(buf.String()), strings.ToLower(c.wantErr)) {
				t.Errorf("error does not say %q: %s", c.wantErr, buf.String())
			}
		})
	}
}

// A canceled request stops the turn and still closes the stream.
func TestStreamRunCanceledStillEnds(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.After(30*time.Second, runtest.Reply("never")))})
	s := NewServer(Config{Agent: rig.Agent, NewSession: func(id string) (*run.Session, error) { return rig.Deps.NewSession(rig.Agent, id) }})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var buf bytes.Buffer
	go func() {
		defer close(done)
		s.streamRun(ctx, json.NewEncoder(&buf), rig.SessionID, "slow")
	}()
	for rig.Model.Calls() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("canceling the request did not end the stream")
	}
	types := streamTypes(t, buf.String())
	if types[len(types)-1] != "message_end" {
		t.Errorf("types = %v", types)
	}
}
