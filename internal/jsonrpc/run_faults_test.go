package jsonrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// The L1 fault set through the socket server's prompt stream: the user sees the
// reply and the notice of each fault, and the stream ends with message_end.
func TestStreamRunRendersTheFaultSet(t *testing.T) {
	for _, f := range runtest.Faults() {
		t.Run(f.Name, func(t *testing.T) {
			rig := runtest.NewRig(t, f)
			s := NewServer(Config{
				Agent: rig.Agent,
				NewSession: func(id string) (*run.Session, error) {
					return rig.Deps.NewSession(rig.Agent, id)
				},
			})
			var buf bytes.Buffer
			s.streamRun(context.Background(), json.NewEncoder(&buf), rig.SessionID, f.Prompt)

			dec := json.NewDecoder(&buf)
			var all string
			var last Event
			for dec.More() {
				var ev Event
				if err := dec.Decode(&ev); err != nil {
					t.Fatal(err)
				}
				all += ev.Delta + ev.Content
				last = ev
			}
			if missing := f.Check(all); len(missing) > 0 {
				t.Errorf("stream lacks %q\nstream: %q", missing, all)
			}
			if last.Type != "message_end" {
				t.Errorf("last event = %q, want message_end", last.Type)
			}
		})
	}
}
