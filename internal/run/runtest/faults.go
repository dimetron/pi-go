package runtest

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/appinit"
	"github.com/dimetron/pi-go/internal/retry"
	"github.com/dimetron/pi-go/internal/run"
	pisession "github.com/dimetron/pi-go/internal/session"
)

// Fault is one scripted failure mode of a run. The same set runs through every
// front end (requirement L1): each adapter renders what the user sees into one
// string and Check compares it with what the fault must show.
type Fault struct {
	Name   string
	Steps  []Step
	Prompt string
	// Tool, when set, registers a tool of that name for the script to call.
	Tool string
	// MaxSteps is the step allowance of the run; 0 uses the default.
	MaxSteps int
	// WantText are substrings of the reply the user must see.
	WantText []string
	// WantNotice are substrings of the notices (or errors) the user must see.
	WantNotice []string
}

// Faults returns the fault set: a transient provider error, a reply cut off at
// the output limit, a refusal, an empty turn, a context overflow, a looping
// model and a model that never stops calling tools.
func Faults() []Fault {
	return []Fault{
		{
			Name:     "transient",
			Steps:    Script(Fail(ErrTransient), Reply("recovered after retry")),
			Prompt:   "go",
			WantText: []string{"recovered after retry"},
			// The retry notice is not asserted: how a front end shows it
			// differs, and the reply arriving is the point.
		},
		{
			Name:       "truncated",
			Steps:      Script(Cut("first half", "edit", "c1"), Reply("second half")),
			Tool:       "edit",
			Prompt:     "go",
			WantText:   []string{"first half", "second half"},
			WantNotice: []string{"cut off at the output limit"},
		},
		{
			Name:       "refusal",
			Steps:      Script(Refusal()),
			Prompt:     "go",
			WantNotice: []string{"refused"},
		},
		{
			Name:       "empty",
			Steps:      Script(Empty(), Empty()),
			Prompt:     "go",
			WantNotice: []string{"without a reply"},
		},
		{
			Name:       "overflow",
			Steps:      Script(Fail(ErrOverflow), Reply("resumed after compaction")),
			Prompt:     "go",
			WantText:   []string{"resumed after compaction"},
			WantNotice: []string{"compacted"},
		},
		{
			Name:       "loop",
			Steps:      Script(Repeat(run.MaxRepeatToolCalls, Call("read", "x")), Reply("changed approach")),
			Tool:       "read",
			Prompt:     "go",
			WantText:   []string{"changed approach"},
			WantNotice: []string{"Loop detected"},
		},
		{
			Name:       "budget",
			Steps:      Script(Call("read", "a1"), Call("read", "a2"), Call("read", "a3"), Call("read", "a4")),
			Tool:       "read",
			MaxSteps:   3,
			Prompt:     "go",
			WantNotice: []string{"Step allowance"},
		},
	}
}

// Check returns what is missing from out, the user-visible rendering of a run.
func (f Fault) Check(out string) []string {
	var missing []string
	for _, want := range append(append([]string(nil), f.WantText...), f.WantNotice...) {
		if !strings.Contains(out, want) {
			missing = append(missing, want)
		}
	}
	return missing
}

// Rig is a real agent over a scripted model, wired the way production wires it:
// the Hub's callbacks on the agent and the same Hub in RunDeps.
type Rig struct {
	Agent     *agent.Agent
	SessionID string
	Deps      *appinit.RunDeps
	Model     *Model
	Svc       *pisession.FileService
}

// NewRig builds a Rig for f. Retries do not sleep and the overflow compaction
// is a stand-in that reports "history compacted".
func NewRig(t testing.TB, f Fault) *Rig {
	t.Helper()
	svc, err := pisession.NewFileService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var cb appinit.Callbacks
	deps := appinit.WireRun(&cb, svc, f.MaxSteps)
	deps.Retry = &retry.Config{MaxRetries: 2, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond}
	deps.Compact = func(context.Context, string) (string, error) { return "history compacted", nil }

	var tools []tool.Tool
	if f.Tool != "" {
		tools = append(tools, (&Recorder{}).Tool(t, f.Tool))
	}
	model := NewModel(f.Steps...)
	ag, err := agent.New(agent.Config{
		Model:                model,
		Tools:                tools,
		Instruction:          "You are a test agent.",
		SessionService:       svc,
		BeforeModelCallbacks: cb.BeforeModel,
		AfterModelCallbacks:  cb.AfterModel,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := ag.CreateSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return &Rig{Agent: ag, SessionID: id, Deps: deps, Model: model, Svc: svc}
}
