package server

import (
	"context"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"

	acpserver "github.com/dimetron/pi-go/internal/acp/server"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// The L1 fault set through the A2A executor over a real run session: the user
// sees the reply and notice of each fault, and the task ends in the state its
// stop reason calls for.
func TestExecutorRendersTheFaultSet(t *testing.T) {
	wantState := map[string]a2a.TaskState{
		"transient": a2a.TaskStateCompleted,
		"truncated": a2a.TaskStateCompleted,
		"refusal":   a2a.TaskStateRejected,
		"empty":     a2a.TaskStateCompleted,
		"overflow":  a2a.TaskStateCompleted,
		"loop":      a2a.TaskStateCompleted,
		"budget":    a2a.TaskStateFailed,
	}
	for _, f := range runtest.Faults() {
		t.Run(f.Name, func(t *testing.T) {
			rig := runtest.NewRig(t, f)
			h, err := acpserver.NewPromptHandlerFor(rig.Agent, rig.SessionID, rig.Deps)
			if err != nil {
				t.Fatal(err)
			}
			e := &piExecutor{handler: h, logger: discardLogger()}
			events, errs := drain(e.Execute(context.Background(), newExecCtx(f.Prompt)))

			var out strings.Builder
			for i, ev := range events {
				if errs[i] != nil {
					out.WriteString(errs[i].Error())
				}
				switch ev := ev.(type) {
				case *a2a.TaskArtifactUpdateEvent:
					for _, p := range ev.Artifact.Parts {
						out.WriteString(p.Text())
					}
				case *a2a.TaskStatusUpdateEvent:
					if ev.Status.Message != nil {
						out.WriteString(extractText(ev.Status.Message))
					}
				}
			}
			if missing := f.Check(out.String()); len(missing) > 0 {
				t.Errorf("A2A output lacks %q\noutput: %q", missing, out.String())
			}
			got := states(events)
			if len(got) == 0 || got[len(got)-1] != wantState[f.Name] {
				t.Errorf("states = %v, want to end in %s", got, wantState[f.Name])
			}
		})
	}
}
