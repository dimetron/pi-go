package run

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/platform"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/retry"
)

// Defaults for Config.
const (
	// DefaultMaxSteps is the number of model calls one user input may use.
	DefaultMaxSteps = 500
	// DefaultMaxQueue bounds queued steers plus follow-ups.
	DefaultMaxQueue = 32
)

var (
	// ErrClosed is returned by Submit after Stop(StopShutdown).
	ErrClosed = errors.New("run: session closed")
	// ErrQueueFull is returned by Submit when too many inputs are queued.
	ErrQueueFull = errors.New("run: input queue full")
	// ErrEmptyInput is returned by Submit for a blank message.
	ErrEmptyInput = errors.New("run: empty input")
)

// Agent is what a Session drives. *agent.Agent satisfies it.
type Agent interface {
	RunWith(ctx context.Context, sessionID, text string, rc adkagent.RunConfig) iter.Seq2[*session.Event, error]
}

// CompactFunc rewrites the session history to free context and returns a
// one-line description of what it did. See autocompact.ForceCompact.
type CompactFunc func(ctx context.Context, sessionID string) (string, error)

// Config configures a Session.
type Config struct {
	Agent     Agent
	SessionID string

	// Hub carries the model callbacks the agent was built with. Without it
	// the step budget, steering, truncation guard and tool ordering are off
	// and only retry, loop recovery and overflow recovery remain.
	Hub *Hub

	// MaxSteps is the model-call allowance of one user input: 0 means
	// DefaultMaxSteps, a negative value means unlimited.
	MaxSteps int
	// MaxQueue is the most steers plus follow-ups held; 0 means DefaultMaxQueue.
	MaxQueue int
	// Retry overrides the transient-error retry policy; nil means the default.
	Retry *retry.Config
	// Compact enables compact-and-resume after a context overflow; nil
	// disables it and the overflow ends the input as an error.
	Compact CompactFunc
	// NewEndCheck, when set, is called once per input and returns the check
	// that decides whether a finished answer may end it.
	NewEndCheck func() EndCheck
}

// Answer describes an input whose model has given a final answer.
type Answer struct {
	// Results holds the last result of each tool called during the input, by
	// tool name.
	Results map[string]map[string]any
}

// EndCheck is asked before an input ends as OutcomeDone. A non-empty prompt
// sends the model back to work with that text, within the step budget; it is
// then asked again after the next answer, so it must bound itself. notice, if
// any, is shown to the user.
type EndCheck func(ctx context.Context, a Answer) (prompt, notice string)

// Session runs user inputs against one agent session, one at a time, on its own
// goroutine. It owns the queues, the step budget and the recoveries between ADK
// runs; ADK keeps the model/tool cycle inside a run.
type Session struct {
	cfg  Config
	base context.Context
	stop context.CancelFunc

	mu      sync.Mutex
	cond    *sync.Cond
	follow  []Input
	steers  []Input
	running bool // an input is being processed
	working bool // running, or inputs are queued
	idleCh  chan struct{}
	closed  bool
	begun   int                // inputs taken off the queue so far
	cancel  context.CancelFunc // cancels the running input

	done chan struct{} // closed when the goroutine has exited

	subMu   sync.Mutex
	subs    map[*subscriber]struct{}
	backlog []Event
	ended   bool
}

// New starts a Session. Stop(StopShutdown) ends its goroutine.
func New(cfg Config) (*Session, error) {
	if cfg.Agent == nil {
		return nil, errors.New("run: Config.Agent is required")
	}
	if cfg.SessionID == "" {
		return nil, errors.New("run: Config.SessionID is required")
	}
	if cfg.MaxSteps == 0 {
		cfg.MaxSteps = DefaultMaxSteps
	}
	if cfg.MaxQueue <= 0 {
		cfg.MaxQueue = DefaultMaxQueue
	}
	base, stop := context.WithCancel(context.Background())
	s := &Session{cfg: cfg, base: base, stop: stop, done: make(chan struct{}), subs: make(map[*subscriber]struct{})}
	s.cond = sync.NewCond(&s.mu)
	go s.loop()
	return s, nil
}

// Submit queues in. With nothing running it starts an input at once. While an
// input runs, a Steer reaches the model at its next step and a FollowUp runs
// when it would end. There is never a second writer to the session.
func (s *Session) Submit(in Input, d Delivery) error {
	if strings.TrimSpace(in.Text) == "" {
		return ErrEmptyInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if len(s.follow)+len(s.steers) >= s.cfg.MaxQueue {
		return ErrQueueFull
	}
	if !s.working {
		s.working = true
		s.idleCh = make(chan struct{})
	}
	if d == Steer && s.running {
		s.steers = append(s.steers, in)
		return nil
	}
	s.follow = append(s.follow, in)
	s.cond.Signal()
	return nil
}

// Subscribe returns the event stream and a function that detaches. Events that
// happen while nobody is subscribed are held (the most recent maxBacklog) and
// delivered to the next subscriber first. Any number of subscribers may attach;
// only the first receives the backlog. The channel closes on detach and after
// Stop(StopShutdown) once its events were delivered.
func (s *Session) Subscribe() (<-chan Event, func()) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	sub := newSubscriber(s.backlog)
	s.backlog = nil
	if s.ended {
		sub.finish()
		return sub.ch, sub.detach
	}
	s.subs[sub] = struct{}{}
	return sub.ch, func() {
		s.subMu.Lock()
		delete(s.subs, sub)
		s.subMu.Unlock()
		sub.detach()
	}
}

// Stop cancels the running input and drops queued ones. With StopShutdown the
// session also ends. It reports whether an input was running (taken off the
// queue, its TurnEnd not yet emitted): that input ends with a TurnEnd, while
// the ones dropped end with nothing. A front end that counts inputs from the
// event stream cannot tell the two apart itself, because the stream lags: an
// input can be running before its first event has been consumed.
func (s *Session) Stop(reason StopReason) (wasRunning bool) {
	s.mu.Lock()
	wasRunning = s.running
	s.follow, s.steers = nil, nil
	if s.cancel != nil {
		s.cancel()
	}
	if reason == StopShutdown {
		s.closed = true
		s.stop()
		s.cond.Broadcast()
	}
	s.settleLocked()
	s.mu.Unlock()
	return wasRunning
}

// ShutdownWait is how long a front end that is about to exit waits for its
// session to wind down (kill the commands of the input it was running).
const ShutdownWait = 5 * time.Second

// Shutdown ends the session and waits, at most wait, for its goroutine to exit.
// Stop alone returns at once: the running input is only canceled, and a tool it
// was running (a foreground command and its process group) is killed by the
// goroutine that observes the cancellation. A process that exits before that
// goroutine has run leaves the command behind. It reports whether the session
// had finished within wait.
func (s *Session) Shutdown(wait time.Duration) bool {
	s.Stop(StopShutdown)
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-s.done:
		return true
	case <-t.C:
		return false
	}
}

// Idle returns a channel that is closed once nothing is running or queued. It
// is already closed when the session is idle.
func (s *Session) Idle() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.working {
		c := make(chan struct{})
		close(c)
		return c
	}
	return s.idleCh
}

// Begun returns how many inputs the session has started. Each one ends with
// exactly one KindTurnEnd, so a subscriber that has been attached from the
// start and has seen as many has caught up with everything that ran.
func (s *Session) Begun() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.begun
}

// MoreAfter reports whether another KindTurnEnd follows for a subscriber that
// has seen seen of them: an input it has not seen the end of, or a queued one.
// Idle cannot answer that, because the event stream and the session's state
// move independently: a turn's end is emitted before the session goes idle, and
// a whole turn may be over before its events are read.
func (s *Session) MoreAfter(seen int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.begun > seen || len(s.follow)+len(s.steers) > 0
}

// settleLocked marks the session idle when nothing is running or queued.
func (s *Session) settleLocked() {
	if s.working && !s.running && len(s.follow) == 0 {
		s.working = false
		close(s.idleCh)
	}
}

func (s *Session) drainSteers() []Input {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.steers
	s.steers = nil
	return out
}

func (s *Session) emit(ev Event) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	if len(s.subs) == 0 {
		s.backlog = append(s.backlog, ev)
		if n := len(s.backlog) - maxBacklog; n > 0 {
			s.backlog = append([]Event(nil), s.backlog[n:]...)
		}
		return
	}
	for sub := range s.subs {
		sub.push(ev)
	}
}

// Done is closed once the session's goroutine has exited, after
// Stop(StopShutdown). Nothing of the session runs after that.
func (s *Session) Done() <-chan struct{} { return s.done }

func (s *Session) loop() {
	defer close(s.done)
	defer func() {
		s.subMu.Lock()
		s.ended = true
		for sub := range s.subs {
			sub.finish()
		}
		s.subMu.Unlock()
	}()
	for {
		in, ictx, ok := s.next()
		if !ok {
			return
		}
		s.runInputSafely(ictx, in)

		s.mu.Lock()
		s.running = false
		if s.cancel != nil {
			s.cancel()
			s.cancel = nil
		}
		// A steer that found no next step becomes the next input.
		s.follow = append(s.steers, s.follow...)
		s.steers = nil
		s.settleLocked()
		s.mu.Unlock()
	}
}

func (s *Session) next() (Input, context.Context, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.follow) == 0 && !s.closed {
		s.cond.Wait()
	}
	if s.closed {
		return Input{}, nil, false
	}
	in := s.follow[0]
	s.follow = s.follow[1:]
	s.running = true
	s.begun++
	ctx, cancel := context.WithCancel(s.base)
	s.cancel = cancel
	return in, ctx, true
}

func (s *Session) runInputSafely(ctx context.Context, in Input) {
	defer func() {
		if r := recover(); r != nil {
			s.emit(Event{Kind: KindTurnEnd, Outcome: OutcomeError,
				Err: fmt.Errorf("agent panic: %v\n%s", r, debug.Stack())})
		}
	}()
	s.runInput(ctx, in)
}

// Prompts the session sends on its own behalf.
const (
	continuePrompt = "Your previous reply was cut off at the output limit. Continue from where it stopped. " +
		"If you were about to call a tool, call it again now with complete arguments, in a shorter form if needed."
	emptyPrompt  = "Your previous reply was empty. Please answer, or call a tool if more work is needed."
	resumePrompt = "The conversation history was compacted because it no longer fit the context window. " +
		"Continue the task from where you left off."
)

// inputState is what one user input accumulates across ADK runs: the budget
// and the once-per-input recoveries live here, not in a run.
type inputState struct {
	used       int
	recoveries int
	compacted  bool
	continued  bool
	nudged     bool
	checked    bool // an end check sent the model back
	check      EndCheck
	results    map[string]map[string]any // last result per tool
}

func (st *inputState) remaining(max int) int {
	if max < 0 {
		return -1
	}
	return max - st.used
}

func (s *Session) runInput(ctx context.Context, in Input) {
	start := time.Now()
	s.emit(Event{Kind: KindInput, Text: in.Text, Synthetic: in.Synthetic})

	var (
		st    = inputState{results: map[string]map[string]any{}}
		usage *genai.GenerateContentResponseUsageMetadata
		text  = in.Text
	)
	if s.cfg.NewEndCheck != nil {
		st.check = s.cfg.NewEndCheck()
	}
	end := func(o Outcome, err error) {
		s.emit(Event{Kind: KindTurnEnd, Outcome: o, Err: err, Usage: usage, Elapsed: time.Since(start)})
	}
	for {
		rem := st.remaining(s.cfg.MaxSteps)
		if rem == 0 {
			s.emit(Event{Kind: KindBudgetExhausted, Text: s.budgetText()})
			end(OutcomeBudget, nil)
			return
		}
		res := s.pass(ctx, text, rem)
		st.used += res.calls
		usage = addUsage(usage, res.usage)
		maps.Copy(st.results, res.results)

		d := s.decide(ctx, &st, res)
		if !d.again {
			end(d.outcome, d.err)
			return
		}
		s.emit(Event{Kind: KindBoundary, Text: d.reason})
		text = d.prompt
		s.emit(Event{Kind: KindInput, Text: text, Synthetic: true})
	}
}

type decision struct {
	again   bool
	prompt  string // next prompt when again
	reason  string
	outcome Outcome
	err     error
}

func stop(o Outcome, err error) decision { return decision{outcome: o, err: err} }

// decide classifies how an ADK run ended and picks the next action.
func (s *Session) decide(ctx context.Context, st *inputState, res passResult) decision {
	switch {
	case ctx.Err() != nil:
		return stop(OutcomeStopped, nil)

	case res.stuck != nil:
		if st.recoveries >= MaxStuckRecoveries {
			return stop(OutcomeLoop, fmt.Errorf("%w (gave up after %d recovery attempt(s))", res.stuck, st.recoveries))
		}
		st.recoveries++
		s.emit(Event{Kind: KindRecovering, Text: fmt.Sprintf(
			"Loop detected (%s) — telling the model and resuming (attempt %d of %d).",
			res.stuck.Detail(), st.recoveries, MaxStuckRecoveries)})
		return decision{again: true, prompt: RecoverPrompt(res.stuck.Detail()), reason: "loop"}

	case errors.Is(res.err, adkagent.ErrLLMCallsLimitExceeded):
		s.emit(Event{Kind: KindBudgetExhausted, Text: s.budgetText()})
		return stop(OutcomeBudget, nil)

	case res.err != nil && IsContextOverflow(res.err) && !st.compacted && s.cfg.Compact != nil:
		st.compacted = true
		msg, err := s.cfg.Compact(ctx, s.cfg.SessionID)
		if err != nil {
			return stop(OutcomeError, fmt.Errorf("compaction after context overflow failed: %w (overflow: %w)", err, res.err))
		}
		s.emit(Event{Kind: KindCompacted, Text: msg})
		return decision{again: true, prompt: resumePrompt, reason: "overflow"}

	case res.err != nil:
		return stop(OutcomeError, res.err)

	case res.lastStep:
		s.emit(Event{Kind: KindBudgetExhausted, Text: s.budgetText()})
		return stop(OutcomeBudget, nil)

	case res.finish == genai.FinishReasonMaxTokens:
		if st.continued {
			s.emit(Event{Kind: KindTruncated, Text: "The reply was cut off at the output limit again; stopping."})
			return stop(OutcomeTruncated, nil)
		}
		st.continued = true
		s.emit(Event{Kind: KindTruncated, Text: "The reply was cut off at the output limit; asking the model to continue."})
		return decision{again: true, prompt: continuePrompt, reason: "truncated"}

	case isRefusal(res.finish):
		s.emit(Event{Kind: KindRefused, Text: string(res.finish)})
		return stop(OutcomeRefused, nil)

	case !res.answered && !st.nudged && !st.checked:
		// One retry per input, here and nowhere else: the run session drives
		// Agent.RunWith, which does not retry an empty turn itself. The nudge
		// is a further pass, so it draws from the same step budget.
		st.nudged = true
		s.emit(Event{Kind: KindRetrying, Text: "The model ended the turn without a reply; asking it once more."})
		return decision{again: true, prompt: emptyPrompt, reason: "empty"}

	case !res.answered && !st.checked:
		s.emit(Event{Kind: KindEmpty, Text: "The model ended the turn without a reply."})
		return stop(OutcomeEmpty, nil)
	}
	return s.endCheck(ctx, st)
}

// endCheck runs the input's end check on a finished answer. After a check sent
// the model back, a reply without text is fine: the answer was already given.
func (s *Session) endCheck(ctx context.Context, st *inputState) decision {
	if st.check == nil || st.remaining(s.cfg.MaxSteps) == 0 {
		return stop(OutcomeDone, nil)
	}
	prompt, notice := st.check(ctx, Answer{Results: st.results})
	if ctx.Err() != nil {
		return stop(OutcomeStopped, nil)
	}
	if notice != "" {
		s.emit(Event{Kind: KindChecked, Text: notice})
	}
	if prompt == "" {
		return stop(OutcomeDone, nil)
	}
	st.checked = true
	return decision{again: true, prompt: prompt, reason: "check"}
}

func (s *Session) budgetText() string {
	return fmt.Sprintf("Step allowance of %d model calls used; the model was asked to report.", s.cfg.MaxSteps)
}

// passResult is how one ADK run ended.
type passResult struct {
	err      error
	stuck    *StuckError
	calls    int
	usage    *genai.GenerateContentResponseUsageMetadata
	finish   genai.FinishReason // of the last model reply
	answered bool               // the last model reply held text or a call
	lastStep bool               // the step budget's last step ran
	results  map[string]map[string]any
}

// pass runs one ADK run and forwards its events.
func (s *Session) pass(ctx context.Context, text string, remaining int) passResult {
	st := &runState{emit: s.emit, steer: s.drainSteers}
	rc := adkagent.RunConfig{StreamingMode: adkagent.StreamingModeSSE}
	if remaining > 0 {
		st.budget = remaining
		// One more than the budget: the last allowed step is ours, and ADK's
		// own limit must not trip before it has reported.
		rc.MaxLLMCalls = remaining + 1
	} else {
		rc.MaxLLMCalls = -1
	}
	if s.cfg.Hub != nil {
		if err := s.cfg.Hub.begin(s.cfg.SessionID, st); err != nil {
			return passResult{err: err}
		}
		defer s.cfg.Hub.end(s.cfg.SessionID, st)
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pctx = platform.WithTaskRunner(pctx, st.taskRunner)
	pctx = retry.WithNotifier(pctx, func(a retry.Attempt) {
		s.emit(Event{Kind: KindRetrying, Text: a.String()})
	})

	rcfg := retry.DefaultConfig()
	if s.cfg.Retry != nil {
		rcfg = *s.cfg.Retry
	}
	attempts := 0
	events := agent.WithRetryContext(pctx, rcfg, func() iter.Seq2[*session.Event, error] {
		attempts++
		if attempts > 1 {
			// A replayed run starts its first model call again; the failed
			// attempt must not count against the budget.
			if st.calls.Load() > 0 {
				st.calls.Add(-1)
			}
			st.last.Store(false)
		}
		return s.cfg.Agent.RunWith(pctx, s.cfg.SessionID, text, rc)
	})

	var (
		res   = passResult{results: map[string]map[string]any{}}
		dedup agent.StreamDedup
		det   Detector
	)
	for ev, err := range events {
		if err != nil {
			res.err = err
			break
		}
		if ev == nil {
			continue
		}
		res.usage = addUsage(res.usage, ev.UsageMetadata)
		// A provider failure is a content-less event; see agent.EventError.
		if e := agent.EventError(ev); e != nil {
			res.err = e
			break
		}
		s.emit(Event{Kind: KindEvent, Session: withoutNote(ev)})
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			if fr := p.FunctionResponse; fr != nil && !ev.Partial {
				res.results[fr.Name] = fr.Response
			}
		}
		if !ev.Partial && ev.Content.Role == genai.RoleModel {
			res.finish = ev.FinishReason
			res.answered = hasText(ev.Content.Parts) || anyCall(ev.Content.Parts)
		}
		dedup.BeginEvent(ev)
		if e := observeEvent(&det, &dedup, ev); e != nil {
			res.stuck = e
			cancel()
			break
		}
	}
	res.calls = int(st.calls.Load())
	res.lastStep = st.last.Load()
	return res
}

// observeEvent feeds one event to the loop detector.
func observeEvent(det *Detector, dedup *agent.StreamDedup, ev *session.Event) *StuckError {
	det.BeginEvent()
	for _, part := range ev.Content.Parts {
		if part.Text != "" {
			if ev.Content.Role == "thinking" || !dedup.SkipText(ev) {
				if e := asStuck(StuckErr(det.ObserveOutput(part.Text))); e != nil {
					return e
				}
			}
		}
		if fc := part.FunctionCall; fc != nil {
			if e := asStuck(StuckErr(det.Observe(fc.ID, fc.Name, fc.Args))); e != nil {
				return e
			}
		}
		if fr := part.FunctionResponse; fr != nil {
			if e := asStuck(StuckErr(det.ObserveResult(fr.ID, fr.Name, fr.Response))); e != nil {
				return e
			}
			_, isErr := fr.Response["error"]
			if e := asStuck(StuckErr(det.ObserveError(fr.ID, fr.Name, isErr))); e != nil {
				return e
			}
		}
	}
	return nil
}

func asStuck(err error) *StuckError {
	var s *StuckError
	if errors.As(err, &s) {
		return s
	}
	return nil
}

// withoutNote returns ev without the truncation note part, so a front end that
// renders both the text and the KindTruncated notice shows the cut-off once.
// ev itself, which the history holds, is not changed.
func withoutNote(ev *session.Event) *session.Event {
	if ev.Content == nil {
		return ev
	}
	for i, p := range ev.Content.Parts {
		if p != nil && p.Text == truncationNote {
			cp := *ev
			c := *ev.Content
			c.Parts = append(append([]*genai.Part(nil), ev.Content.Parts[:i]...), ev.Content.Parts[i+1:]...)
			cp.Content = &c
			return &cp
		}
	}
	return ev
}
