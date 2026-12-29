package run_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/retry"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// fastRetry retries without sleeping.
var fastRetry = &retry.Config{MaxRetries: 2, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond}

type rigOpts struct {
	steps    []runtest.Step
	tools    []tool.Tool
	maxSteps int
	compact  run.CompactFunc
	noHub    bool
	hub      *run.Hub
	endCheck func() run.EndCheck
}

// rig is a Session over a scripted model, with its events collected.
type rig struct {
	t     *testing.T
	agent *runtest.Agent
	hub   *run.Hub
	sess  *run.Session

	mu     sync.Mutex
	events []run.Event
	ends   chan struct{}
	cancel func()
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	hub := o.hub
	var wire func(session.Service) ([]llmagent.BeforeModelCallback, []llmagent.AfterModelCallback)
	if !o.noHub {
		// The Hub needs the session service, which the agent creates.
		wire = func(svc session.Service) ([]llmagent.BeforeModelCallback, []llmagent.AfterModelCallback) {
			if hub == nil {
				hub = run.NewHub(run.HubConfig{Sessions: svc})
			}
			return []llmagent.BeforeModelCallback{hub.BeforeModel()}, hub.AfterModelChain()
		}
	}
	ag := runtest.NewAgent(t, runtest.Options{Steps: o.steps, Tools: o.tools, Wire: wire})
	sess, err := run.New(run.Config{
		Agent: ag, SessionID: ag.SessionID, Hub: hub, MaxSteps: o.maxSteps,
		Retry: fastRetry, Compact: o.compact, NewEndCheck: o.endCheck,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, agent: ag, hub: hub, sess: sess, ends: make(chan struct{}, 64)}
	ch, cancel := sess.Subscribe()
	r.cancel = cancel
	go func() {
		for ev := range ch {
			r.mu.Lock()
			r.events = append(r.events, ev)
			r.mu.Unlock()
			if ev.Kind == run.KindTurnEnd {
				r.ends <- struct{}{}
			}
		}
	}()
	t.Cleanup(func() { shutdown(sess); cancel() })
	return r
}

// submit queues text as a follow-up.
func (r *rig) submit(text string) {
	r.t.Helper()
	if err := r.sess.Submit(run.Input{Text: text}, run.FollowUp); err != nil {
		r.t.Fatal(err)
	}
}

// waitEnd waits for n more KindTurnEnd events.
func (r *rig) waitEnd(n int) {
	r.t.Helper()
	for range n {
		select {
		case <-r.ends:
		case <-time.After(20 * time.Second):
			r.t.Fatalf("timed out waiting for a turn to end; events: %v", r.kinds())
		}
	}
}

// run submits text and waits for its turn to end.
func (r *rig) run(text string) { r.t.Helper(); r.submit(text); r.waitEnd(1) }

func (r *rig) snapshot() []run.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]run.Event(nil), r.events...)
}

func (r *rig) kinds() []run.Kind {
	var ks []run.Kind
	for _, e := range r.snapshot() {
		ks = append(ks, e.Kind)
	}
	return ks
}

func (r *rig) count(k run.Kind) int {
	n := 0
	for _, e := range r.snapshot() {
		if e.Kind == k {
			n++
		}
	}
	return n
}

// ends returns every TurnEnd, in order.
func (r *rig) turnEnds() []run.Event {
	var out []run.Event
	for _, e := range r.snapshot() {
		if e.Kind == run.KindTurnEnd {
			out = append(out, e)
		}
	}
	return out
}

func (r *rig) outcome() run.Outcome {
	r.t.Helper()
	te := r.turnEnds()
	if len(te) == 0 {
		r.t.Fatal("no turn ended")
	}
	return te[len(te)-1].Outcome
}

// finalText is the text of the last non-partial model event.
func (r *rig) finalText() string {
	text := ""
	for _, e := range r.snapshot() {
		if e.Kind != run.KindEvent || e.Session.Partial || e.Session.Content == nil || e.Session.Content.Role != "model" {
			continue
		}
		s := ""
		for _, p := range e.Session.Content.Parts {
			s += p.Text
		}
		text = s
	}
	return text
}

func contains(parts []string, sub string) bool {
	for _, p := range parts {
		if strings.Contains(p, sub) {
			return true
		}
	}
	return false
}

// shutdown ends s and waits until nothing of it runs, so the test's temp
// directory is not written to while it is removed.
func shutdown(s *run.Session) {
	s.Stop(run.StopShutdown)
	<-s.Done()
}
