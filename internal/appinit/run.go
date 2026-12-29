package appinit

import (
	"encoding/json"
	"strings"
	"time"

	"google.golang.org/adk/v2/session"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/retry"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/subagent"
	"github.com/dimetron/pi-go/internal/tools"
)

// RunDeps is what a front end needs to drive an agent through internal/run:
// the Hub whose callbacks Build installed on the agent, the step allowance and
// the overflow compaction. Every front end gets it from [Build] the same way,
// so none can run without the step budget, steering, truncation guard and tool
// ordering.
//
// The zero value and a nil *RunDeps are usable: a Session built from them has
// retry, loop recovery and the default step allowance, but no Hub-backed rules.
// That is what a test agent built without Build gets.
type RunDeps struct {
	Hub      *run.Hub
	MaxSteps int
	// Compact rewrites the history after a context overflow. Set it once the
	// summarizer and session service exist (autocompact.ForceCompact).
	Compact run.CompactFunc
	// Retry overrides the transient-error policy. Nil means the default.
	Retry *retry.Config
	// Background is the registry behind the subagent tool's background mode
	// (nil without an orchestrator). Long-lived front ends connect its sink to
	// their session; one-shot modes wait on it (see BackgroundWait).
	Background *tools.BackgroundRegistry
	// BackgroundWait bounds how long a one-shot mode waits for background
	// subagents after the turn ends, before stopping them. Zero uses the
	// subagent absolute timeout.
	BackgroundWait time.Duration
}

// WireRun is what Build does when Options.Sessions is set; it is exported for
// tests that build an agent without the sandbox. It creates the Hub over svc and
// installs its callbacks on cb: the
// before-model callback is appended and the after-model chain is rebuilt with
// the Hub in front, because ADK runs only the first after-model callback that
// returns a response.
func WireRun(cb *Callbacks, svc session.Service, maxSteps int) *RunDeps {
	return wireRun(cb, svc, maxSteps, nil)
}

func wireRun(cb *Callbacks, svc session.Service, maxSteps int, effects run.CallEffectFunc) *RunDeps {
	hub := run.NewHub(run.HubConfig{Sessions: svc, CallEffects: effects})
	cb.BeforeModel = append(cb.BeforeModel, hub.BeforeModel())
	cb.AfterModel = hub.AfterModelChain(cb.AfterModel...)
	return &RunDeps{Hub: hub, MaxSteps: maxSteps}
}

// ResolveMaxSteps picks the model-call allowance of one user input: the flag
// when set (non-zero), else the configured maxSteps, else zero, which the run
// session reads as its default. A negative value means unlimited.
func ResolveMaxSteps(cfg config.Config, flag int) int {
	if flag != 0 {
		return flag
	}
	return cfg.MaxSteps
}

// NewSession starts a run session for sessionID on ag. Stop it with
// Stop(run.StopShutdown) when the front end ends.
func (d *RunDeps) NewSession(ag run.Agent, sessionID string) (*run.Session, error) {
	return d.NewCheckedSession(ag, sessionID, nil)
}

// NewCheckedSession is NewSession with an end check (see run.EndCheck).
func (d *RunDeps) NewCheckedSession(ag run.Agent, sessionID string, newCheck func() run.EndCheck) (*run.Session, error) {
	cfg := run.Config{Agent: ag, SessionID: sessionID, NewEndCheck: newCheck}
	if d != nil {
		cfg.Hub, cfg.MaxSteps, cfg.Compact, cfg.Retry = d.Hub, d.MaxSteps, d.Compact, d.Retry
	}
	return run.New(cfg)
}

// BackgroundWaitTimeout is how long a one-shot mode waits for background
// subagents: BackgroundWait, else the subagent absolute timeout.
func (d *RunDeps) BackgroundWaitTimeout() time.Duration {
	if d != nil && d.BackgroundWait > 0 {
		return d.BackgroundWait
	}
	return subagent.ResolveTimeout(0).Absolute
}

// SubagentEffects classifies tool calls for the Hub's ordering: the subagent
// tool is read-only when every agent it names cannot change the parent's
// files, which lets such calls run in parallel with other read-only calls. An
// agent cannot when it runs in a worktree (its edits are isolated) or its tool
// list has no write, edit or bash. An unknown agent, an ACP or codex agent
// (which run their own tools) and an agent with no tool list are Mutates.
// list and stop only touch the children. Every other tool keeps its
// DefaultEffects class.
func SubagentEffects(orch *subagent.Orchestrator) run.CallEffectFunc {
	return func(name string, args map[string]any) run.Effect {
		if name != "subagent" || orch == nil {
			return run.DefaultEffects(name)
		}
		var in tools.SubagentInput
		if b, err := json.Marshal(args); err != nil || json.Unmarshal(b, &in) != nil {
			return run.Mutates
		}
		if in.Action == "list" || in.Action == "stop" {
			return run.ReadOnly
		}
		var names []string
		switch {
		case len(in.Tasks) > 0:
			for _, t := range in.Tasks {
				names = append(names, t.Agent)
			}
		case len(in.Chain) > 0:
			for _, c := range in.Chain {
				names = append(names, c.Agent)
			}
		default:
			names = append(names, in.Agent)
		}
		for _, n := range names {
			ac, err := orch.LookupAgent(n)
			if err != nil || (!ac.Worktree && in.Base == "" && !cannotWrite(ac.Tools)) {
				return run.Mutates
			}
		}
		return run.ReadOnly
	}
}

// cannotWrite reports a non-empty tool list with no tool that changes files.
func cannotWrite(list []string) bool {
	if len(list) == 0 {
		return false
	}
	// The child parses the list this way, so "*" and "ba*" count too.
	allow, ok := tools.ParseToolAllowlist(strings.ToLower(strings.Join(list, ",")))
	return ok && !allow.Allows("write") && !allow.Allows("edit") && !allow.Allows("bash")
}
