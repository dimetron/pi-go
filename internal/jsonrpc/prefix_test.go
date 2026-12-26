package jsonrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// A background result that finished between prompts goes in front of the next
// prompt, because each prompt's session ends with it.
func TestStreamRunPutsPromptPrefixInFront(t *testing.T) {
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("ok"))})
	s := NewServer(Config{
		Agent:        rig.Agent,
		PromptPrefix: func() string { return "[Background subagent finished: handle bg-1]\n\n" },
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
