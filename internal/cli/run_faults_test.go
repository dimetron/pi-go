package cli

import (
	"context"
	"testing"

	"github.com/dimetron/pi-go/internal/run/runtest"
)

// The L1 fault set (runtest.Faults) through print and JSON mode: each fault
// must show the user the reply and notice it is specified to.
func TestPrintAndJSONModesRenderTheFaultSet(t *testing.T) {
	for _, f := range runtest.Faults() {
		t.Run("print/"+f.Name, func(t *testing.T) {
			rig := runtest.NewRig(t, f)
			var runErr error
			stderr := captureStderr(t, func() {
				stdout := captureStdout(t, func() {
					runErr = runPrint(context.Background(), rig.Agent, rig.SessionID, f.Prompt, nil, "", rig.Deps)
				})
				stdoutSeen = stdout
			})
			out := stdoutSeen + stderr
			if runErr != nil {
				out += runErr.Error()
			}
			if missing := f.Check(out); len(missing) > 0 {
				t.Errorf("print output lacks %q\nstdout: %q\nstderr: %q\nerr: %v", missing, stdoutSeen, stderr, runErr)
			}
		})
		t.Run("json/"+f.Name, func(t *testing.T) {
			rig := runtest.NewRig(t, f)
			var runErr error
			stderr := captureStderr(t, func() {
				stdout := captureStdout(t, func() {
					runErr = runJSON(context.Background(), rig.Agent, rig.SessionID, f.Prompt, nil, "m", "p", rig.Deps)
				})
				stdoutSeen = stdout
			})
			out := stdoutSeen + stderr
			if runErr != nil {
				out += runErr.Error()
			}
			if missing := f.Check(out); len(missing) > 0 {
				t.Errorf("json output lacks %q\nstdout: %q\nstderr: %q\nerr: %v", missing, stdoutSeen, stderr, runErr)
			}
		})
	}
}

// stdoutSeen carries stdout out of the nested capture; the subtests run one
// after another.
var stdoutSeen string
