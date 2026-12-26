package runtest

import (
	"context"
	"iter"
	"sync"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	pisession "github.com/dimetron/pi-go/internal/session"
)

const (
	appName = "runtest"
	userID  = "u"
)

// Options configure an Agent. They mirror what an adapter passes to
// agent.Config, so a test wires the run session's callbacks the way production
// does.
type Options struct {
	Steps  []Step
	Tools  []tool.Tool
	Before []llmagent.BeforeModelCallback
	After  []llmagent.AfterModelCallback
	// Wire, when set, runs after the session service exists and returns more
	// callbacks to install: the Hub needs the service, the agent needs the
	// Hub's callbacks, exactly as in an adapter.
	Wire func(svc session.Service) (before []llmagent.BeforeModelCallback, after []llmagent.AfterModelCallback)
}

// Agent is a minimal stand-in for *agent.Agent: an ADK runner over the file
// session service with a scripted Model. It satisfies run.Agent.
type Agent struct {
	Model     *Model
	Svc       *pisession.FileService
	Dir       string
	SessionID string
	runner    *runner.Runner
}

// NewAgent builds an Agent with one session.
func NewAgent(t testing.TB, o Options) *Agent {
	t.Helper()
	dir := t.TempDir()
	svc, err := pisession.NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := svc.Create(context.Background(), &session.CreateRequest{AppName: appName, UserID: userID})
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{Model: NewModel(o.Steps...), Svc: svc, Dir: dir, SessionID: resp.Session.ID()}
	before, after := o.Before, o.After
	if o.Wire != nil {
		b, af := o.Wire(svc)
		before, after = append(before, b...), append(after, af...)
	}
	la, err := llmagent.New(llmagent.Config{
		Name: "runtest", Model: a.Model, Tools: o.Tools,
		BeforeModelCallbacks: before, AfterModelCallbacks: after,
	})
	if err != nil {
		t.Fatal(err)
	}
	a.runner, err = runner.New(runner.Config{AppName: appName, Agent: la, SessionService: svc})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// RunWith implements run.Agent.
func (a *Agent) RunWith(ctx context.Context, sessionID, text string, rc adkagent.RunConfig) iter.Seq2[*session.Event, error] {
	return a.runner.Run(ctx, userID, sessionID, genai.NewContentFromText(text, genai.RoleUser), rc)
}

// Events reads the persisted session back through a fresh service.
func (a *Agent) Events(t testing.TB) []*session.Event {
	t.Helper()
	svc, err := pisession.NewFileService(a.Dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.Get(context.Background(), &session.GetRequest{AppName: appName, UserID: userID, SessionID: a.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	var out []*session.Event
	for ev := range got.Session.Events().All() {
		out = append(out, ev)
	}
	return out
}

// Texts flattens persisted events as Flatten does requests.
func (a *Agent) Texts(t testing.TB) []string {
	t.Helper()
	var out []string
	for _, ev := range a.Events(t) {
		if ev.Content != nil {
			out = append(out, Flatten([]*genai.Content{ev.Content})...)
		}
	}
	return out
}

// Recorder is a tool that logs how it was used, for ordering tests.
type Recorder struct {
	mu      sync.Mutex
	Ran     []string // ids in start order
	Done    []string // ids in finish order
	active  int
	MaxLive int // most calls ever running at once
	Hold    time.Duration
	// Barrier, when > 0, makes each call wait until that many calls are in
	// flight together (or BarrierWait passes, default 3s), so a test can prove
	// overlap without a wall-clock bound: a serial run never reaches it.
	Barrier     int
	BarrierWait time.Duration
	gate        chan struct{}
	released    bool
	// Racy is incremented without a lock when Unsafe is set, on purpose: run
	// concurrently, two calls are a data race the race detector reports and a
	// lost update the test can assert on.
	Racy   int
	Unsafe bool
}

// Tool builds a tool called name. Each call holds for r.Hold, bumps the
// unlocked counter and records its id.
func (r *Recorder) Tool(t testing.TB, name string) tool.Tool {
	t.Helper()
	type in struct {
		ID string `json:"id"`
	}
	tl, err := functiontool.New(functiontool.Config{Name: name, Description: name}, func(_ adkagent.Context, a in) (map[string]any, error) {
		r.mu.Lock()
		r.Ran = append(r.Ran, a.ID)
		r.active++
		r.MaxLive = max(r.MaxLive, r.active)
		hold := r.Hold
		var gate chan struct{}
		if r.Barrier > 0 && !r.released {
			if r.gate == nil {
				r.gate = make(chan struct{})
			}
			gate = r.gate
			if r.active >= r.Barrier {
				close(gate)
				r.released = true
			}
		}
		wait := r.BarrierWait
		r.mu.Unlock()
		if gate != nil {
			if wait == 0 {
				wait = 3 * time.Second
			}
			select {
			case <-gate:
			case <-time.After(wait):
			}
		}

		if r.Unsafe {
			v := r.Racy // deliberately unsynchronised: see Racy
			time.Sleep(hold)
			r.Racy = v + 1
		} else {
			time.Sleep(hold)
		}

		r.mu.Lock()
		r.active--
		r.Done = append(r.Done, a.ID)
		r.mu.Unlock()
		return map[string]any{"ok": a.ID}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tl
}

// Started is the number of calls that have begun.
func (r *Recorder) Started() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.Ran)
}
