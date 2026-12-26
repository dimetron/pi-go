package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/run/runtest"
)

// The L1 fault set through the TUI's turn loop: the reply and the notice of
// each fault reach the transcript channel.
func TestRunAgentLoopRendersTheFaultSet(t *testing.T) {
	for _, f := range runtest.Faults() {
		t.Run(f.Name, func(t *testing.T) {
			m, _ := steerModel(t, f)
			m.agentCh = make(chan agentMsg, 256)
			go m.runAgentLoop(context.Background(), f.Prompt, m.agentCh, m.agentRun())

			var out strings.Builder
			timeout := time.After(30 * time.Second)
		loop:
			for {
				select {
				case msg, ok := <-m.agentCh:
					if !ok {
						break loop
					}
					switch v := msg.(type) {
					case agentTextMsg:
						out.WriteString(v.text)
					case agentWarningMsg:
						out.WriteString(v.text + "\n")
					case agentDoneMsg:
						if v.err != nil {
							out.WriteString(v.err.Error())
						}
					}
				case <-timeout:
					t.Fatal("turn did not finish")
				}
			}
			if missing := f.Check(out.String()); len(missing) > 0 {
				t.Errorf("TUI output lacks %q\noutput: %q", missing, out.String())
			}
		})
	}
}
