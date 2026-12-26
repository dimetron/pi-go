package run

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// maxParallelTools bounds a batch of read-only tool calls.
const maxParallelTools = 8

// truncationNote is appended to a reply cut off at the output limit, for the
// model's history. Users are told by the KindTruncated notice, so the note is
// withheld from the events the session forwards (see withoutNote).
const truncationNote = "[The reply was cut off at the output limit; its tool call was not executed.]"

// HubConfig configures a Hub.
type HubConfig struct {
	// Sessions is the session service the agent persists to. Steer messages
	// are appended through it: a model callback has no usable ctx.Session().
	Sessions session.Service
	// Effects classifies tools. Nil means DefaultEffects.
	Effects EffectFunc
	// CallEffects, when set, classifies a call by its arguments as well, for
	// a tool whose effect depends on them (the subagent tool: read-only when
	// the named agent cannot write). It replaces Effects.
	CallEffects CallEffectFunc
}

// CallEffectFunc classifies one tool call by name and arguments.
type CallEffectFunc func(toolName string, args map[string]any) Effect

// Hub holds the model callbacks the run session depends on. One Hub serves any
// number of sessions: all per-run state lives in a record keyed by session ID,
// which a Session registers for the length of one ADK run.
//
// An adapter wires it in two places: the callbacks go to agent construction
// (BeforeModel, AfterModelChain) and the same Hub goes to run.New.
type Hub struct {
	cfg  HubConfig
	mu   sync.Mutex
	runs map[string]*runState
}

// NewHub returns a Hub.
func NewHub(cfg HubConfig) *Hub {
	if cfg.Effects == nil {
		cfg.Effects = DefaultEffects
	}
	if cfg.CallEffects == nil {
		eff := cfg.Effects
		cfg.CallEffects = func(name string, _ map[string]any) Effect { return eff(name) }
	}
	return &Hub{cfg: cfg, runs: make(map[string]*runState)}
}

// runState is the state of one ADK run. The task runner closes over it, so it
// is per run, never shared between runs or sessions.
type runState struct {
	budget int // model calls this run may make; 0 = unlimited
	calls  atomic.Int32
	last   atomic.Bool // the current model call is the last allowed one

	// mutates is the per-run "the reply being executed holds a mutating call"
	// cell. AfterModel sets it from each final response; the task runner reads
	// it when ADK hands it that response's batch. Replies and batches of one
	// run are strictly sequential, so one cell per run is enough.
	mutates atomic.Bool

	steer func() []Input
	emit  func(Event)
}

var errRunActive = errors.New("run: session already has a run in progress")

func (h *Hub) begin(sessionID string, st *runState) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, busy := h.runs[sessionID]; busy {
		return errRunActive
	}
	h.runs[sessionID] = st
	return nil
}

func (h *Hub) end(sessionID string, st *runState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.runs[sessionID] == st {
		delete(h.runs, sessionID)
	}
}

func (h *Hub) state(sessionID string) *runState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runs[sessionID]
}

// taskRunner is installed with platform.WithTaskRunner on the context of one
// ADK run. A batch whose reply held a mutating call runs one task at a time in
// call order; any other batch runs in parallel up to maxParallelTools. Every
// task runs exactly once, also after ctx is canceled: ADK does not skip tasks
// itself and a skipped one would leave a call without a response.
func (st *runState) taskRunner(ctx context.Context, tasks []func(context.Context)) {
	if len(tasks) <= 1 || st.mutates.Load() {
		for _, task := range tasks {
			task(ctx)
		}
		return
	}
	sem := make(chan struct{}, maxParallelTools)
	var wg sync.WaitGroup
	for _, task := range tasks {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			task(ctx)
		}()
	}
	wg.Wait()
}

// reportPrompt is added to the request of the last allowed step.
const reportPrompt = "You have used your step allowance for this request. Do not call any tool. " +
	"Reply now with a short report: what is done, what is left, and what you would do next."

// BeforeModel returns the callback that applies the step budget and drains the
// steer queue. It never returns a response, so its position among the other
// before-model callbacks does not matter.
func (h *Hub) BeforeModel() llmagent.BeforeModelCallback {
	return func(ctx adkagent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
		st := h.state(ctx.SessionID())
		if st == nil {
			return nil, nil
		}
		n := int(st.calls.Add(1))
		if err := h.injectSteers(ctx, st, req); err != nil {
			return nil, err
		}
		if st.budget > 0 && n >= st.budget {
			st.last.Store(true)
			req.Contents = append(req.Contents, genai.NewContentFromText(reportPrompt, genai.RoleUser))
			if req.Config != nil {
				req.Config.Tools = nil
			}
		}
		return nil, nil
	}
}

// injectSteers adds queued steer messages to this step's request and to the
// session. Both are needed: the request is already built from the session, so
// appending to the session alone would show the text one step late. The event
// lands after the last tool response and before the next model reply, so it can
// never sit between a call and its response.
func (h *Hub) injectSteers(ctx adkagent.Context, st *runState, req *model.LLMRequest) error {
	if st.steer == nil {
		return nil
	}
	for _, in := range st.steer() {
		c := genai.NewContentFromText(in.Text, genai.RoleUser)
		req.Contents = append(req.Contents, c)
		if h.cfg.Sessions == nil {
			continue
		}
		got, err := h.cfg.Sessions.Get(ctx, &session.GetRequest{
			AppName: ctx.AppName(), UserID: ctx.UserID(), SessionID: ctx.SessionID(),
		})
		if err != nil {
			return fmt.Errorf("steer: load session: %w", err)
		}
		ev := session.NewEvent(ctx, ctx.InvocationID())
		ev.Author = "user"
		ev.Content = c
		if err := h.cfg.Sessions.AppendEvent(ctx, got.Session, ev); err != nil {
			return fmt.Errorf("steer: append event: %w", err)
		}
		if st.emit != nil {
			st.emit(Event{Kind: KindSteered, Text: in.Text})
		}
	}
	return nil
}

// AfterModelChain returns the after-model callbacks to give agent construction
// in place of rest: one callback that applies the run session's rules to the
// response and then runs rest on the result.
//
// ADK stops at the first after-model callback that returns a response, so a
// separate callback placed before the tracing one would hide the response from
// it (its span would never close). Chaining here keeps rest's semantics: the
// first of rest that returns a response wins.
func (h *Hub) AfterModelChain(rest ...llmagent.AfterModelCallback) []llmagent.AfterModelCallback {
	return []llmagent.AfterModelCallback{func(ctx adkagent.Context, resp *model.LLMResponse, err error) (*model.LLMResponse, error) {
		cur, changed := resp, false
		if st := h.state(ctx.SessionID()); st != nil && err == nil && resp != nil {
			if repl := h.afterModel(st, resp); repl != nil {
				cur, changed = repl, true
			}
		}
		for _, cb := range rest {
			r, e := cb(ctx, cur, err)
			if e != nil {
				return nil, e
			}
			if r != nil {
				cur, changed = r, true
				break
			}
		}
		if !changed {
			return nil, nil
		}
		return cur, nil
	}}
}

// AfterModel is AfterModelChain with nothing to chain.
func (h *Hub) AfterModel() llmagent.AfterModelCallback { return h.AfterModelChain()[0] }

// afterModel returns a replacement for resp, or nil to keep it.
func (h *Hub) afterModel(st *runState, resp *model.LLMResponse) *model.LLMResponse {
	hasCalls := resp.Content != nil && anyCall(resp.Content.Parts)

	// The last allowed step: the model was asked to report, so a call here is
	// dropped. Removing the declarations is not enough: ADK still resolves a
	// call the model invents. A reply that held only calls gets a fallback
	// text, never an empty message.
	if st.last.Load() {
		if !hasCalls {
			return nil
		}
		out := stripCalls(resp)
		if !resp.Partial && !hasText(out.Content.Parts) {
			out.Content.Parts = append(out.Content.Parts, &genai.Part{Text: fmt.Sprintf(
				"[Step allowance of %d model calls reached; tool calls were not run.]", st.budget)})
		}
		return out
	}
	if resp.Partial || resp.Content == nil {
		return nil
	}

	// A reply cut off at the output limit may hold a call with half-written
	// arguments. Keep the text and the finish reason, drop the calls, add a
	// note. The reply then ends the ADK run, and the session continues once.
	if resp.FinishReason == genai.FinishReasonMaxTokens && hasCalls {
		st.mutates.Store(false)
		out := stripCalls(resp)
		out.Content.Parts = append(out.Content.Parts, &genai.Part{Text: truncationNote})
		return out
	}

	mut := false
	if hasCalls {
		for _, p := range resp.Content.Parts {
			if p.FunctionCall != nil && h.cfg.CallEffects(p.FunctionCall.Name, p.FunctionCall.Args) == Mutates {
				mut = true
			}
		}
	}
	st.mutates.Store(mut)
	return nil
}

func anyCall(parts []*genai.Part) bool {
	for _, p := range parts {
		if p != nil && p.FunctionCall != nil {
			return true
		}
	}
	return false
}

func hasText(parts []*genai.Part) bool {
	for _, p := range parts {
		if p != nil && p.Text != "" && !p.Thought {
			return true
		}
	}
	return false
}

// stripCalls copies resp without its function calls. FinishReason and every
// other field are kept.
func stripCalls(resp *model.LLMResponse) *model.LLMResponse {
	out := *resp
	c := *resp.Content
	c.Parts = nil
	for _, p := range resp.Content.Parts {
		if p != nil && p.FunctionCall == nil {
			c.Parts = append(c.Parts, p)
		}
	}
	out.Content = &c
	return &out
}
