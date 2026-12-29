package pirpc

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// The L1 fault set through the pi RPC server: the reply and notice of each
// fault reach the client as text, and every prompt settles.
func TestServerRendersTheFaultSet(t *testing.T) {
	for _, f := range runtest.Faults() {
		t.Run(f.Name, func(t *testing.T) {
			rig := runtest.NewRig(t, f)
			sess, err := rig.Deps.NewSession(rig.Agent, rig.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop(run.StopShutdown)
			out := &syncBuf{}
			s := NewServer(Config{
				Agent: rig.Agent, SessionID: rig.SessionID, Session: sess, Out: out,
				In: strings.NewReader(`{"type":"prompt","id":"p","message":"` + f.Prompt + `"}` + "\n"),
			})
			if err := s.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			events := decodeLines(t, out.String())
			text := strings.Join(assistantDeltas(events, "text_delta"), "")
			if missing := f.Check(text); len(missing) > 0 {
				t.Errorf("RPC text lacks %q\ntext: %q", missing, text)
			}
			types := eventTypes(events)
			if types[len(types)-1] != "agent_settled" {
				t.Errorf("last event = %q, want agent_settled", types[len(types)-1])
			}
		})
	}
}

// A second prompt sent while a turn runs is queued and gets its own settle.
func TestSecondPromptDuringRunIsQueued(t *testing.T) {
	f := runtest.Faults()[0]
	rig := runtest.NewRig(t, f)
	var in bytes.Buffer
	in.WriteString(`{"type":"prompt","id":"1","message":"a"}` + "\n" + `{"type":"prompt","id":"2","message":"b"}` + "\n")
	out := &syncBuf{}
	s := NewServer(Config{Agent: rig.Agent, SessionID: rig.SessionID, Out: out, In: &in})
	_ = rig
	if err := s.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ty := range eventTypes(decodeLines(t, out.String())) {
		if ty == "agent_settled" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("agent_settled count = %d, want 2 (one per prompt)", n)
	}
}
