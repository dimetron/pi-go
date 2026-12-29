package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/extension"
	"github.com/dimetron/pi-go/internal/logger"
	"github.com/dimetron/pi-go/internal/otel"
	"github.com/dimetron/pi-go/internal/permission"
	"github.com/dimetron/pi-go/internal/provider"
	agentrun "github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/tools"
)

// extractAgentType returns a label for the subagent tool call by inspecting
// its args. For single-agent mode it returns the "type"/"agent" field. For
// parallel (tasks[]) or chain (chain[]) invocations it concatenates unique
// agent names with "+" — so "agent[claude+gemini]" renders for a parallel
// call. Returns "" when no type information is available.
func extractAgentType(args map[string]any) string {
	if t, _ := args["type"].(string); t != "" {
		return t
	}
	if a, _ := args["agent"].(string); a != "" {
		return a
	}
	collect := func(list []any) string {
		seen := make(map[string]struct{})
		var names []string
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["agent"].(string)
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
		return strings.Join(names, "+")
	}
	if tasks, ok := args["tasks"].([]any); ok {
		if label := collect(tasks); label != "" {
			return label
		}
	}
	if chain, ok := args["chain"].([]any); ok {
		if label := collect(chain); label != "" {
			return label
		}
	}
	return ""
}

// agentMsg wraps messages coming from the agent goroutine via a channel.
type agentMsg interface{ agentMsg() }

type agentTextMsg struct{ text string }
type agentThinkingMsg struct{ text string }
type agentToolCallMsg struct {
	// id is the provider's function-call ID, the only thing that pairs a
	// result with its own call when a turn issues several calls to the same
	// tool at once. Empty when a provider omits it, or for the synthetic
	// grounding pair.
	id   string
	name string
	args map[string]any
}
type agentToolResultMsg struct {
	id      string // matches the agentToolCallMsg.id this answers
	name    string
	content string
}
type agentDoneMsg struct{ err error }

// agentUsageMsg carries the per-turn token usage block to the TUI at the end of
// a successful turn. It arrives after the reply text and before the channel
// close that synthesizes agentDoneMsg, so the summary renders directly under
// the answer.
//
// elapsed is the turn's wall-clock time, measured across the whole agent loop —
// every model call, tool call and stuck recovery — not just the final response.
type agentUsageMsg struct {
	usage   *genai.GenerateContentResponseUsageMetadata
	elapsed time.Duration
}

// agentWarningMsg carries a non-fatal problem with the turn into the
// transcript. The turn keeps running; the user just needs to know the reply
// they are reading is not the whole reply.
type agentWarningMsg struct{ text string }

// agentInputMsg reports an input the run session started or took up after the
// turn's own prompt: a steer that reached the model at its next step, or one
// that found no next step and ran as an input of its own. The transcript shows
// it as a user message followed by the reply it caused.
type agentInputMsg struct{ text string }

// agentSubEventMsg carries a streamed event from a running subagent to the TUI.
type agentSubEventMsg struct {
	agentID       string // which subagent
	kind          string // "tool_call", "tool_result", "text"
	content       string
	pipelineID    string // groups agents in same call
	pipelineMode  string // "single", "parallel", "chain"
	pipelineStep  int    // 1-based position
	pipelineTotal int    // total agents in pipeline
}

func (agentTextMsg) agentMsg()       {}
func (agentThinkingMsg) agentMsg()   {}
func (agentToolCallMsg) agentMsg()   {}
func (agentToolResultMsg) agentMsg() {}
func (agentDoneMsg) agentMsg()       {}
func (agentUsageMsg) agentMsg()      {}
func (agentWarningMsg) agentMsg()    {}
func (agentInputMsg) agentMsg()      {}
func (agentSubEventMsg) agentMsg()   {}

// addUsage folds one LLM response's usage block into a running per-turn total.
// It returns dst unchanged when src is nil, so callers need no nil check. A
// turn is one or more model calls (tool loops, stuck recoveries), and only
// final responses carry non-nil usage, so summing yields the turn's true token
// spend rather than the last response's.
func addUsage(dst, src *genai.GenerateContentResponseUsageMetadata) *genai.GenerateContentResponseUsageMetadata {
	if src == nil {
		return dst
	}
	if dst == nil {
		cp := *src
		return &cp
	}
	dst.PromptTokenCount += src.PromptTokenCount
	dst.CandidatesTokenCount += src.CandidatesTokenCount
	dst.CachedContentTokenCount += src.CachedContentTokenCount
	dst.ThoughtsTokenCount += src.ThoughtsTokenCount
	dst.TotalTokenCount += src.TotalTokenCount
	return dst
}

// formatTurnUsage renders a per-turn token summary as one dim line: input,
// cached reads, output, reasoning, total, and how long the turn took. It
// returns "" when u is nil or all-zero, so a provider that reports no usage
// shows no line rather than "0 in · 0 out" — the elapsed time rides along with
// the token tally rather than standing on its own.
func formatTurnUsage(u *genai.GenerateContentResponseUsageMetadata, elapsed time.Duration) string {
	if u == nil {
		return ""
	}
	in := int64(u.PromptTokenCount)
	out := int64(u.CandidatesTokenCount)
	cache := int64(u.CachedContentTokenCount)
	total := int64(u.TotalTokenCount)
	if total <= 0 {
		total = in + out + int64(u.ThoughtsTokenCount)
	}
	if in == 0 && out == 0 && cache == 0 &&
		u.ThoughtsTokenCount == 0 && total == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(formatTokenCount(in))
	b.WriteString(" in")
	if cache > 0 {
		b.WriteString(" (")
		b.WriteString(formatTokenCount(cache))
		b.WriteString(" cached)")
	}
	b.WriteString(" · ")
	b.WriteString(formatTokenCount(out))
	b.WriteString(" out")
	if u.ThoughtsTokenCount > 0 {
		b.WriteString(" · ")
		b.WriteString(formatTokenCount(int64(u.ThoughtsTokenCount)))
		b.WriteString(" reasoning")
	}
	b.WriteString(" · ")
	b.WriteString(formatTokenCount(total))
	b.WriteString(" total")
	if elapsed > 0 {
		b.WriteString(" · took ")
		b.WriteString(formatTurnDuration(elapsed))
	}
	return b.String()
}

// formatTurnDuration renders a turn's wall-clock time at a precision that suits
// its magnitude: milliseconds under a second, one decimal of seconds under a
// minute, and whole minutes and hours above that. Sub-second precision on a
// ten-minute turn is noise, and rounding a fast turn to "0s" hides it.
func formatTurnDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d/time.Minute), int(d/time.Second)%60)
	default:
		return fmt.Sprintf("%dh %02dm", int(d/time.Hour), int(d/time.Minute)%60)
	}
}

// waitForAgent returns a Cmd that waits for the next message on the agent channel.
func waitForAgent(ch chan agentMsg) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return agentDoneMsg{}
		}
		return msg
	}
}

// systemNoticeMsg carries a short system message into the chat transcript.
type systemNoticeMsg struct{ text string }

// waitForSystemNotice blocks on the notice channel and delivers the next
// message. Re-armed after each delivery, like waitForSubEvent.
func waitForSystemNotice(ch <-chan string) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		text, ok := <-ch
		if !ok {
			return nil
		}
		return systemNoticeMsg{text: text}
	}
}

func waitForSubEvent(ch <-chan AgentSubEvent) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		return agentSubEventMsg{
			agentID:       ev.AgentID,
			kind:          ev.Kind,
			content:       ev.Content,
			pipelineID:    ev.PipelineID,
			pipelineMode:  ev.Mode,
			pipelineStep:  ev.Step,
			pipelineTotal: ev.Total,
		}
	}
}

// cancelAgent stops a running agent and drains its channel.
//
// It returns the command for the next queued prompt, if any. That is not
// optional: draining the channel is what removes the agentDoneMsg that
// startNextPrompt is otherwise only ever reached from, so a prompt already
// queued when the user pressed Esc would sit in pendingPrompts forever with an
// idle UI and nothing left to start it.
func (m *model) cancelAgent() tea.Cmd {
	m.resolveApproval(permission.DenyOnce, "")
	if m.agentCancel != nil {
		m.agentCancel()
		m.agentCancel = nil
	}
	// Esc is the way out of an automatic loop. Without this the canceled turn
	// reports done, handleAgentDone asks whether to continue, and the goal
	// immediately starts the turn the user just stopped.
	if m.goalActive() {
		m.goalCanceled = true
		m.chatModel.AppendMeta("Goal loop stopped. /goal resume to continue.")
		// The tool must stop accepting reports for a cycle that is no longer
		// running, or a late completion would close a goal the user just stopped.
		m.publishGoalState()
	}
	m.running = false
	// The turn is over, so a pending Esc confirmation no longer refers to
	// anything. Leaving it armed would let one press interrupt the next turn.
	m.escArmedUntil = time.Time{}
	m.statusModel.ActiveTool = ""
	m.statusModel.ActiveTools = nil
	m.chatModel.Streaming = ""
	m.chatModel.Thinking = ""
	if m.face != nil {
		m.face.SetMood(MoodIdle)
	}
	if m.agentCh != nil {
		go func(ch chan agentMsg) {
			// Drain remaining messages. The agent loop closes the channel
			// via defer close(m.agentCh) when it exits. If the agent loop
			// is stuck (e.g. blocked on an LLM call that ignores context
			// cancellation), the close may never happen — guard with a
			// timeout so this goroutine doesn't leak forever.
			timer := time.NewTimer(10 * time.Second)
			defer timer.Stop()
			for {
				select {
				case _, ok := <-ch:
					if !ok {
						return
					}
				case <-timer.C:
					return
				}
			}
		}(m.agentCh)
		m.agentCh = nil
	}
	_, cmd := m.startNextPrompt()
	return cmd
}

func (m *model) newAgentCtx() (context.Context, context.CancelFunc) {
	return context.WithCancel(m.ctx)
}

func (m *model) startAgentLoop(prompt string) tea.Cmd {
	ch := make(chan agentMsg, 64)
	m.agentCh = ch
	agentCtx, agentCancel := m.newAgentCtx()
	m.agentCancel = agentCancel
	go m.runAgentLoop(agentCtx, prompt, ch, m.agentRun())
	return waitForAgent(m.agentCh)
}

// agentRunConfig is the slice of cfg the agent loop needs, read once on the
// Update goroutine and handed over by value.
//
// The loop used to reach through m.cfg for these while it ran. Update writes
// m.cfg from a dozen places — /model swaps LLM, ModelName, ProviderName and
// ActiveRole, /plan replaces SessionID, skill creation rewrites Skills, and
// init assigns Agent and Logger outright — so the loop's read and Update's
// write are two goroutines touching the same words. Nothing structural
// separated them; the only reason it held was that handleModelCommand happens
// to return early while m.running.
//
// Commit 35c3b25 fixed the sibling case, the agent channel, the same way: pass
// what the goroutine needs rather than let it reach for the live struct.
// Grouping the fields into a sub-struct would not have helped — the race is
// about who may read m, not about how m is laid out.
type agentRunConfig struct {
	agent     *agent.Agent
	sessionID string
	logger    *logger.Logger
	// sess is the run session the turn is submitted to; nil when the model has
	// no agent.
	sess *agentrun.Session
	// cp takes the pre-turn file checkpoint; nil when checkpoints are off.
	cp *checkpointer
	// synthetic marks a turn the TUI starts for a background subagent result:
	// it is not a user turn, so it is neither checkpointed nor shown as input.
	synthetic bool
	// record appends a stats record to the session's trajectory.
	record statsFunc
}

func (m *model) agentRun() agentRunConfig {
	return agentRunConfig{
		record:    m.statsRecorder(),
		agent:     m.cfg.Agent,
		sessionID: m.cfg.SessionID,
		logger:    m.cfg.Logger,
		sess:      m.runSession(),
		cp:        m.checkpointer(),
	}
}

// runSession returns the run session for the current agent and session ID,
// starting it on first use and again when either changed (/plan opens a new
// session). The session owns retry, loop and overflow recovery, the step
// budget and steering; the TUI renders its events. Call from the Update
// goroutine only.
func (m *model) runSession() *agentrun.Session {
	if m.cfg.Agent == nil || m.cfg.SessionID == "" {
		return nil
	}
	if m.runSess != nil && m.runSessAgent == m.cfg.Agent && m.runSessID == m.cfg.SessionID {
		return m.runSess
	}
	m.stopRunSession()
	sess, err := m.cfg.Run.NewCheckedSession(m.cfg.Agent, m.cfg.SessionID,
		newTurnCheck(m.cfg.LifecycleHooks, m.cfg.Logger, m.statsRecorder()))
	if err != nil {
		m.cfg.Logger.Errorf("starting run session: %v", err)
		return nil
	}
	m.runSess, m.runSessAgent, m.runSessID = sess, m.cfg.Agent, m.cfg.SessionID
	return sess
}

// stopRunSession ends the run session, canceling anything it is running.
func (m *model) stopRunSession() {
	if m.runSess != nil {
		m.runSess.Stop(agentrun.StopShutdown)
		m.runSess = nil
	}
}

type queuedPrompt struct {
	text     string
	mentions []string
	// automatic marks a prompt the /goal loop queued rather than one the user
	// typed. It changes two things: the session title is not derived from it (a
	// loop restarting eight times would otherwise rename the session after the
	// first cycle's boilerplate), and it is not stored as the prompt /retry
	// replays.
	automatic bool
}

const maxPendingPrompts = 32

// handleRetry re-sends the last prompt after a turn failed. It is the recovery
// path for a provider failure that outlived its own retry budget — a refused
// connection to a local gateway, say, which no amount of automatic retrying
// will clear because nothing is listening yet.
//
// Refuses unless a previous turn actually failed, so it can never replay a
// prompt whose answer is already on screen, and stays silent while a turn runs.
// A turn the user canceled counts as not-failed, so Esc is never replayed.
func (m *model) handleRetry() (tea.Model, tea.Cmd) {
	switch {
	case m.running:
		return m, m.setFlash("Still running")
	case m.lastPrompt == "" || !m.lastPromptFailed:
		return m, m.setFlash("Nothing to retry")
	}
	// A queued prompt would otherwise run ahead of the retry.
	m.pendingPrompts = nil
	return m.enqueuePrompt(m.lastPrompt, m.lastMentions)
}

// steerPrompt hands a prompt typed during a turn to the run session as a steer:
// it reaches the model at the turn's next step, and running tools are left to
// finish. The transcript shows it when the model receives it (agentInputMsg).
// A steer that finds no next step because the model was already answering runs
// as the turn after.
func (m *model) steerPrompt(text string, mentions []string) (tea.Model, tea.Cmd) {
	sess := m.runSession()
	if sess == nil {
		// No session to steer: queue it behind the running turn instead.
		return m.enqueuePrompt(text, mentions)
	}
	promptText := promptWithMentions(text, mentions)
	if err := sess.Submit(agentrun.Input{Text: promptText}, agentrun.Steer); err != nil {
		if errors.Is(err, agentrun.ErrQueueFull) {
			m.flash = "Prompt queue full"
		} else {
			m.flash = "Could not steer: " + err.Error()
		}
		return m, nil
	}
	if m.cfg.Logger != nil {
		m.cfg.Logger.UserMessage(promptText)
	}
	return m, nil
}

// promptWithMentions appends the referenced-file annotations for @mentions.
func promptWithMentions(text string, mentions []string) string {
	if len(mentions) == 0 {
		return text
	}
	var refs strings.Builder
	refs.WriteString(text)
	refs.WriteString("\n")
	for _, path := range mentions {
		refs.WriteString("\n[Referenced file: ")
		refs.WriteString(path)
		refs.WriteString("]")
	}
	return refs.String()
}

// withoutMentions is the text the user typed, without the annotations
// promptWithMentions added.
func withoutMentions(prompt string) string {
	if i := strings.Index(prompt, "\n\n[Referenced file: "); i >= 0 {
		return prompt[:i]
	}
	return prompt
}

func (m *model) enqueuePrompt(text string, mentions []string) (tea.Model, tea.Cmd) {
	if len(m.pendingPrompts) >= maxPendingPrompts {
		m.flash = "Prompt queue full"
		return m, nil
	}
	m.pendingPrompts = append(m.pendingPrompts, queuedPrompt{text: text, mentions: append([]string(nil), mentions...)})
	return m.startNextPrompt()
}

// startNextPrompt begins the oldest queued prompt, if the UI is idle. The steer
// flag is cleared here rather than in submitPrompt so a queued turn always
// starts unsteered, however it was reached.
func (m *model) startNextPrompt() (tea.Model, tea.Cmd) {
	if m.running || m.undo != nil || len(m.pendingPrompts) == 0 {
		return m, nil
	}
	next := m.pendingPrompts[0]
	m.pendingPrompts = m.pendingPrompts[1:]
	return m.submitQueuedPrompt(next)
}

// submitQueuedPrompt sends the oldest queued prompt, distinguishing the loop's
// own turns from the user's.
func (m *model) submitQueuedPrompt(q queuedPrompt) (tea.Model, tea.Cmd) {
	return m.submit(q.text, q.mentions, q.automatic)
}

// submitPrompt sends a user prompt to the agent.
func (m *model) submitPrompt(text string, mentions []string) (tea.Model, tea.Cmd) {
	return m.submit(text, mentions, false)
}

// submit sends one prompt to the agent. automatic marks a prompt the /goal loop
// queued: it travels the same path, but it neither titles the session nor becomes
// what /retry replays.
func (m *model) submit(text string, mentions []string, automatic bool) (tea.Model, tea.Cmd) {
	// Append referenced file annotations for @mentions.
	promptText := promptWithMentions(text, mentions)

	if m.cfg.Logger != nil {
		m.cfg.Logger.UserMessage(promptText)
	}

	// Auto-set the session title from the first line of the user prompt and
	// emit OSC 0 to update the terminal window/tab title. Best-effort: a
	// session service that doesn't support titles (or a non-TTY stdout) is
	// a no-op, never a turn blocker.
	//
	// Skipped for the loop's own prompts, which would otherwise name the session
	// after "Continue pursuing the session goal (cycle 3 of 8)".
	if !automatic {
		m.applySessionTitle(text)
	}

	m.chatModel.Messages = append(m.chatModel.Messages, message{role: "user", content: text})
	m.chatModel.Messages = append(m.chatModel.Messages, message{role: "assistant", content: ""})
	m.chatModel.Streaming = ""
	m.chatModel.Thinking = ""
	m.running = true
	m.chatModel.Scroll = 0
	if m.face != nil {
		m.face.SetMood(MoodThinking)
	}

	m.matrix.feed("init", m.mainWidth())

	// Remember what was asked, so a turn that dies under a provider failure can
	// be re-sent without retyping it (see handleRetry). The flag is cleared here
	// rather than on success so a retry of a retry stays offerable.
	//
	// The loop's prompts are not remembered: /retry exists to re-send what the
	// user asked for, and replaying "Continue pursuing the session goal (cycle 4
	// of 8)" after the loop was stopped would restart work they ended.
	if !automatic {
		m.lastPrompt = text
		m.lastMentions = append([]string(nil), mentions...)
		m.lastPromptFailed = false
	}

	// After /undo the model's history still says the files were changed.
	if m.pendingNote != "" {
		promptText = m.pendingNote + "\n\n" + promptText
		m.pendingNote = ""
	}

	return m, tea.Batch(m.startAgentLoop(promptText), matrixTickCmd())
}

// applySessionTitle derives a short title from the user prompt, records it on
// the session via the agent, and stores it on the model so the next View()
// carries it to the terminal as the window/tab title. It is safe to call with
// empty text (no-op) or when the agent is nil (the TUI's unit tests don't wire
// one).
func (m *model) applySessionTitle(prompt string) {
	// Skip the persist+OSC step if the derived title is empty, but always run
	// deriveSessionTitle so the first-line / trim rules are shared with the
	// /title command.
	_ = m.setSessionTitle(deriveSessionTitle(prompt))
}

// setSessionTitle is the shared primitive for "make this string the session
// title now". It folds to a single line, updates the in-memory title, and
// forwards to the agent (when wired) so the title is persisted to the session
// metadata. Pass "" to clear the title back to the app default; an all-whitespace
// or all-control input also resolves to "". Returns the effective title that
// was applied (empty when cleared), which the caller can echo to the user.
//
// Errors from the agent's SetSessionTitle are deliberately swallowed: titles
// are metadata, and a service that doesn't support them (e.g. ADK in-memory)
// must not block a turn or a slash command.
func (m *model) setSessionTitle(text string) string {
	title := strings.TrimSpace(text)
	if i := strings.IndexByte(title, '\n'); i >= 0 {
		title = strings.TrimSpace(title[:i])
	}
	// Update the model field unconditionally so /clear, the auto-derive path,
	// and /title all funnel through the same View() → formatTerminalTitle
	// pipeline (which sanitizes C0 controls for the OSC 0 envelope).
	m.sessionTitle = title
	if m.cfg.Agent != nil && m.cfg.SessionID != "" {
		_ = m.cfg.Agent.SetSessionTitle(m.cfg.SessionID, title)
	}
	return title
}

// runAgentLoop submits prompt to the run session and forwards the session's
// events to the channel until the turn ends. The channel is passed in rather
// than read from m.agentCh: the goroutine outlives the Update call that started
// it, and a subsequent turn's handleAgentDone→startNextPrompt chain replaces
// m.agentCh before this goroutine finishes unwinding (defer close). Reading the
// shared field here would race with that write and, worse, could close the next
// turn's channel. Capturing the channel by value makes every send target the
// channel this turn actually owns.
//
// Retry, loop recovery, overflow compaction, truncation and the step budget are
// the run session's; this only renders what it reports.
func (m *model) runAgentLoop(ctx context.Context, prompt string, ch chan agentMsg, run agentRunConfig) {
	defer close(ch)
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			// The session log, not stderr: the TUI holds the alternate
			// screen, so a stack trace printed here would be painted over
			// the UI. The panic still reaches the user as the turn's error.
			run.logger.Errorf("agent loop panicked: %v\n%s", r, stack)
			ch <- agentDoneMsg{err: fmt.Errorf("agent panic: %v", r)}
		}
	}()

	// Guard against missing agent config (unit tests)
	if run.agent == nil || run.sess == nil {
		ch <- agentDoneMsg{err: fmt.Errorf("agent not configured")}
		return
	}

	log := run.logger
	sess := run.sess

	// Start a top-level OTEL span for the entire agent run, inheriting the
	// per-response context so Esc/Ctrl+C can interrupt it without quitting the TUI.
	tracer := otel.Tracer("pi-go")
	ctx, span := tracer.Start(ctx, "agent.prompt")
	defer span.End()
	span.SetAttributes(
		otel.AttributeInt("prompt.length", len(prompt)),
	)

	// One file checkpoint per user turn, taken here so the walk of a large
	// project never blocks the UI goroutine. A background result's turn is not a
	// user turn. Notices (large files skipped, nested repos) ride the turn.
	if !run.synthetic {
		for _, n := range run.cp.takeRecorded(ctx, prompt, run.record) {
			ch <- agentWarningMsg{text: n}
		}
	}

	// Esc cancels now: stopping the session cancels the running input, its
	// model call and its tools, and drops any queued steer.
	events, detach := sess.Subscribe()
	defer detach()
	if err := sess.Submit(agentrun.Input{Text: prompt, Synthetic: run.synthetic}, agentrun.FollowUp); err != nil {
		log.Error(err.Error())
		ch <- agentDoneMsg{err: err}
		return
	}
	// A turn dropped before it started emits no end event; gone says so.
	gone := make(chan struct{})
	defer context.AfterFunc(ctx, func() {
		sess.Stop(agentrun.StopUser)
		<-sess.Idle()
		close(gone)
	})()

	st := &turnRender{
		m: m, ch: ch, log: log, provider: m.cfg.ProviderName, record: run.record,
		grounded: map[string]bool{}, started: time.Now(), first: !run.synthetic,
	}
	st.pump(sess, events, gone)
}

// turnRender renders one turn's run session events.
type turnRender struct {
	m        *model
	ch       chan agentMsg
	log      *logger.Logger
	provider string
	record   statsFunc
	// grounded keys the searches already shown: GroundingMetadata repeats on
	// every streamed chunk of the response it grounds.
	grounded map[string]bool
	dedup    agent.StreamDedup
	usage    *genai.GenerateContentResponseUsageMetadata
	started  time.Time
	// first is true until the turn's own input started: it is already in the
	// transcript, so only inputs after it are announced.
	first bool
}

// pump forwards events until the turn, with any steer it ran as a further
// input, has ended.
func (t *turnRender) pump(sess *agentrun.Session, events <-chan agentrun.Event, gone <-chan struct{}) {
	for {
		var ev agentrun.Event
		select {
		case e, ok := <-events:
			if !ok {
				t.finish(nil)
				return
			}
			ev = e
		case <-gone:
			t.ch <- agentDoneMsg{err: context.Canceled}
			return
		}
		if done := t.handle(ev); done {
			return
		}
		if ev.Kind != agentrun.KindTurnEnd {
			continue
		}
		// A steer that found no next step runs as the next input; wait for
		// it or for the session to settle.
		idle := sess.Idle()
		select {
		case <-idle:
			t.finish(nil)
			return
		case next, ok := <-events:
			if !ok {
				t.finish(nil)
				return
			}
			if t.handle(next) {
				return
			}
		case <-gone:
			t.ch <- agentDoneMsg{err: context.Canceled}
			return
		}
		// Back to the loop for the rest of that input.
	}
}

// finish reports the end of the turn: the usage line, or the error.
func (t *turnRender) finish(err error) {
	if err != nil {
		t.log.Error(err.Error())
		t.ch <- agentDoneMsg{err: err}
		return
	}
	if t.usage != nil {
		t.ch <- agentUsageMsg{usage: t.usage, elapsed: time.Since(t.started)}
	}
}

// handle renders one event and reports whether the turn is over.
func (t *turnRender) handle(ev agentrun.Event) bool {
	if text, ok := agentrun.NoticeText(ev); ok {
		t.log.Info(text)
		t.ch <- agentWarningMsg{text: text}
		return false
	}
	switch ev.Kind {
	case agentrun.KindInput:
		t.dedup = agent.StreamDedup{}
		if ev.Synthetic {
			return false
		}
		if t.first {
			t.first = false
			return false
		}
		t.ch <- agentInputMsg{text: withoutMentions(ev.Text)}
	case agentrun.KindSteered:
		t.ch <- agentInputMsg{text: withoutMentions(ev.Text)}
	case agentrun.KindBoundary:
		t.dedup = agent.StreamDedup{}
	case agentrun.KindEvent:
		t.event(ev.Session)
	case agentrun.KindTurnEnd:
		t.usage = addUsage(t.usage, ev.Usage)
		t.record.add("turn_end", map[string]any{"outcome": ev.Outcome.String(), "duration_ms": ev.Elapsed.Milliseconds()})
		switch ev.Outcome {
		case agentrun.OutcomeError, agentrun.OutcomeLoop:
			t.finish(ev.Err)
			return true
		case agentrun.OutcomeStopped:
			t.ch <- agentDoneMsg{err: context.Canceled}
			return true
		}
	}
	return false
}

// event forwards one session event's parts to the TUI channel.
func (t *turnRender) event(ev *session.Event) {
	// Gemini grounding and OpenAI's built-in web_search both run
	// server-side: neither produces a FunctionCall part, so without this
	// the search is invisible — the model just answers with fresh facts and
	// no sign it searched. The only evidence is GroundingMetadata riding on
	// the response, so surface it as a synthetic tool call/result pair,
	// labeled for the provider that searched. Checked before the Content
	// nil-guard, since the metadata hangs off the event, not the content.
	t.m.emitGroundingEvents(t.ch, ev.GroundingMetadata, t.provider, t.grounded, t.log)

	if text := finishWarning(ev); text != "" {
		t.ch <- agentWarningMsg{text: text}
	}
	if ev.Content == nil {
		return
	}
	t.dedup.BeginEvent(ev)
	for _, part := range ev.Content.Parts {
		t.part(ev, part)
	}
}

// part forwards one part of an event.
func (t *turnRender) part(ev *session.Event, part *genai.Part) {
	if part.Text != "" {
		if ev.Content.Role == "thinking" {
			t.log.Thinking(ev.Author, part.Text)
			t.ch <- agentThinkingMsg{text: part.Text}
		} else if t.dedup.SkipText(ev) {
			return // aggregate re-send; deltas already went out
		} else {
			t.log.LLMText(ev.Author, part.Text)
			t.ch <- agentTextMsg{text: part.Text}
		}
	}
	if fc := part.FunctionCall; fc != nil {
		t.log.ToolCall(ev.Author, fc.Name, fc.Args)
		t.ch <- agentToolCallMsg{id: fc.ID, name: fc.Name, args: fc.Args}
	}
	if fr := part.FunctionResponse; fr != nil {
		respJSON, _ := json.Marshal(fr.Response)
		t.log.ToolResult(ev.Author, fr.Name, string(respJSON))
		t.ch <- agentToolResultMsg{id: fr.ID, name: fr.Name, content: string(respJSON)}
	}
}

// handleAgentInput shows an input the run session took up mid-turn.
func (m *model) handleAgentInput(msg agentInputMsg) (tea.Model, tea.Cmd) {
	m.chatModel.Messages = append(m.chatModel.Messages, message{role: "user", content: msg.text})
	m.chatModel.Messages = append(m.chatModel.Messages, message{role: "assistant", content: ""})
	m.chatModel.Streaming = ""
	m.chatModel.Thinking = ""
	m.chatModel.Scroll = 0
	return m, waitForAgent(m.agentCh)
}

// handleAgentThinking processes an agentThinkingMsg.
func (m *model) handleAgentThinking(msg agentThinkingMsg) (tea.Model, tea.Cmd) {
	if m.face != nil {
		m.face.SetMood(MoodThinking)
	}
	m.matrix.feed(msg.text, m.mainWidth())
	// Thinking buffers the open reasoning block only, for the same reason
	// Streaming does in handleAgentText: a tool call between two reasoning
	// blocks starts a new message, and a carried-over buffer would repeat the
	// earlier block inside it.
	if len(m.chatModel.Messages) > 0 && m.chatModel.Messages[len(m.chatModel.Messages)-1].role == "thinking" {
		m.chatModel.Thinking += msg.text
		m.chatModel.Messages[len(m.chatModel.Messages)-1].content = m.chatModel.Thinking
	} else {
		m.chatModel.Thinking = msg.text
		m.chatModel.Messages = append(m.chatModel.Messages, message{
			role: "thinking", content: m.chatModel.Thinking,
		})
	}
	m.chatModel.Scroll = 0
	return m, waitForAgent(m.agentCh)
}

// handleAgentWarning processes an agentWarningMsg.
func (m *model) handleAgentWarning(msg agentWarningMsg) (tea.Model, tea.Cmd) {
	m.chatModel.AppendWarning(msg.text)
	return m, waitForAgent(m.agentCh)
}

// handleAgentUsage appends the per-turn token summary to the transcript. A nil
// or all-zero usage block renders nothing, so providers that omit usage are
// indistinguishable from a turn that happened to report zero.
func (m *model) handleAgentUsage(msg agentUsageMsg) (tea.Model, tea.Cmd) {
	if s := formatTurnUsage(msg.usage, msg.elapsed); s != "" {
		m.chatModel.AppendMeta(s)
	}
	return m, waitForAgent(m.agentCh)
}

// handleAgentText processes an agentTextMsg.
func (m *model) handleAgentText(msg agentTextMsg) (tea.Model, tea.Cmd) {
	if m.face != nil {
		m.face.SetMood(MoodSpeaking)
	}
	if m.chatModel.Thinking != "" {
		m.chatModel.Thinking = ""
		if len(m.chatModel.Messages) > 0 && m.chatModel.Messages[len(m.chatModel.Messages)-1].role == "thinking" {
			// The reasoning block becomes the shell for the answer that follows
			// it. That is a brand-new empty message, so the text accumulator has
			// to restart here too — otherwise the block below appends to a
			// buffer left over from the message before the last tool call.
			m.chatModel.Messages[len(m.chatModel.Messages)-1] = message{role: "assistant", content: ""}
			m.chatModel.Streaming = ""
		}
	}
	m.matrix.feed(msg.text, m.mainWidth())
	// Keep chronology stable: only update a trailing assistant message.
	// If the latest message is a tool event, append a new assistant message
	// so rendered order matches event order.
	//
	// Streaming buffers the message currently being rendered, not the whole
	// turn: a tool card closes the open message, so the next text delta starts
	// a fresh block and the accumulator restarts with it. Carrying the buffer
	// across a tool call made every later block re-render every earlier one,
	// glued together without a separator ("...say hi." + "agy ran cleanly").
	//
	// A closed block — an error, a warning, a meta note — closes the message the
	// same way a tool card does. It shares the "assistant" role, so without the
	// guard a warning raised mid-turn (a retry, a truncation, a loop recovery)
	// absorbs the rest of the reply: the notice text is overwritten and the
	// answer is drawn in the warning's orange, unwrapped and unrendered.
	if n := len(m.chatModel.Messages); n > 0 && m.chatModel.Messages[n-1].role == "assistant" &&
		!m.chatModel.Messages[n-1].closed() {
		m.chatModel.Streaming += msg.text
		m.chatModel.Messages[n-1].content = m.chatModel.Streaming
	} else {
		m.chatModel.Streaming = msg.text
		m.chatModel.Messages = append(m.chatModel.Messages, message{
			role:    "assistant",
			content: m.chatModel.Streaming,
		})
	}
	m.chatModel.Scroll = 0
	if len(m.chatModel.TraceLog) > 0 && m.chatModel.TraceLog[len(m.chatModel.TraceLog)-1].kind == "llm" {
		m.chatModel.TraceLog[len(m.chatModel.TraceLog)-1].detail = m.chatModel.Streaming
	} else {
		m.chatModel.TraceLog = append(m.chatModel.TraceLog, traceEntry{
			time: time.Now(), kind: "llm", summary: "LLM response", detail: msg.text,
		})
	}
	return m, waitForAgent(m.agentCh)
}

// handleAgentToolCall processes an agentToolCallMsg.
func (m *model) handleAgentToolCall(msg agentToolCallMsg) (tea.Model, tea.Cmd) {
	if m.face != nil {
		m.face.SetMood(MoodToolCall)
	}
	if m.statusModel.ActiveTools == nil {
		m.statusModel.ActiveTools = make(map[string]time.Time)
	}
	m.statusModel.ActiveTools[msg.name] = time.Now()
	m.statusModel.ActiveTool = msg.name
	m.statusModel.ToolStart = time.Now()
	m.matrix.feed(msg.name, m.mainWidth())
	argsJSON, _ := json.MarshalIndent(msg.args, "", "  ")
	m.chatModel.TraceLog = append(m.chatModel.TraceLog, traceEntry{
		time:    time.Now(),
		kind:    "tool_call",
		summary: fmt.Sprintf(">>> %s", msg.name),
		detail:  string(argsJSON),
	})
	toolIn := toolCallSummary(msg.name, msg.args)
	handle, _ := msg.args["handle"].(string)
	if isBashControl(msg.name) {
		toolIn = m.bashControlToolIn(msg.name, msg.args, toolIn)
	}
	if isBashPoll(msg.name) {
		if i := findPollCard(m.chatModel.Messages, handle); i >= 0 {
			card := &m.chatModel.Messages[i]
			card.toolID = msg.id
			card.pollCount++
			card.pendingRefresh = true
			return m, waitForAgent(m.agentCh)
		}
	}
	newMsg := message{
		role: "tool", tool: msg.name, toolIn: toolIn, toolID: msg.id,
		// The handle identifies the command this card polls, so the next poll of
		// the same handle can find and refresh this card instead of adding one.
		// Only bash cards use agentID for live-event routing (handleBashEvent
		// filters on tool=="bash"), so reusing the field here cannot cross wires.
		agentID: handle, pollCount: 1,
	}
	if msg.name == "agent" || msg.name == "subagent" || msg.name == "a2a" {
		// A single subagent tool call in parallel/chain mode spawns N children.
		// Render one card per child so the user sees agent[pi], agent[claude],
		// ... instead of a collapsed agent[pi+claude+...] card. Each card
		// carries its own type + title and will later be matched to its spawn
		// event by agent-ID prefix. A2A calls render the same card shape, with
		// the configured agent name (agent_name) as the bracketed label.
		subMsgs := splitSubagentCards(newMsg, msg.args)
		m.chatModel.Messages = append(m.chatModel.Messages, subMsgs...)
		return m, waitForAgent(m.agentCh)
	}
	m.chatModel.Messages = append(m.chatModel.Messages, newMsg)
	return m, waitForAgent(m.agentCh)
}

// splitSubagentCards fans a single subagent tool call out into one visual
// tool-message card per spawned child. Single-agent mode returns one card
// with the agent/type name and prompt; parallel (tasks[]) and chain (chain[])
// modes return one card per entry so the event stream for each child renders
// under its own agent[...] header.
func splitSubagentCards(base message, args map[string]any) []message {
	if cards := buildListCards(base, args["tasks"]); len(cards) > 0 {
		return cards
	}
	if cards := buildListCards(base, args["chain"]); len(cards) > 0 {
		return cards
	}
	single := base
	single.agentType = extractAgentType(args)
	prompt, _ := args["prompt"].(string)
	if prompt == "" {
		prompt, _ = args["task"].(string)
	}
	single.agentTitle = truncatePrompt(prompt)
	// A2A calls carry the configured agent name in agent_name; render it
	// verbatim in the bracket so the card reads agent[istio-agent] rather than
	// collapsing to agent[pi].
	if base.tool == "a2a" {
		if name, _ := args["agent_name"].(string); name != "" {
			single.agentLabel = name
		}
	}
	return []message{single}
}

// buildListCards expands a tasks[]/chain[] array into one message per entry.
// Returns nil when the value isn't an array of {agent, task} maps.
func buildListCards(base message, raw any) []message {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	var out []message
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		agent, _ := m["agent"].(string)
		if agent == "" {
			continue
		}
		prompt, _ := m["task"].(string)
		if prompt == "" {
			prompt, _ = m["prompt"].(string)
		}
		card := base
		card.agentType = agent
		card.agentTitle = truncatePrompt(prompt)
		out = append(out, card)
	}
	return out
}

// findUnassignedAgentCard locates the best tool-message card to bind to an
// incoming spawn event. Preference order:
//  1. Walk newest-to-oldest, pick an unassigned card whose agentType is the
//     name prefix of agentID (e.g. agentID "claude-1720…" matches the card
//     with agentType "claude").
//  2. Fall back to the first unassigned card, so single-agent invocations
//     (where the spawned ID may not carry a matching prefix) still bind.
//
// Returns -1 if no unassigned card exists.
func findUnassignedAgentCard(messages []message, agentID string) int {
	agentName := agentID
	if dash := strings.IndexByte(agentID, '-'); dash > 0 {
		agentName = agentID[:dash]
	}
	fallback := -1
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.tool != "agent" && m.tool != "subagent" {
			continue
		}
		if m.agentID != "" {
			continue
		}
		if agentName != "" && m.agentType == agentName {
			return i
		}
		if fallback == -1 {
			fallback = i
		}
	}
	return fallback
}

// maxStoredAgentTitle bounds the prompt preview stored on an agent card. It is
// deliberately generous so a wide terminal can show a longer title — the actual
// visible length is decided at render time by agentCardHeader against the
// terminal width. This is only a storage cap, so a pathological prompt cannot
// bloat the message.
const maxStoredAgentTitle = 200

// truncatePrompt shortens a prompt to a single-line preview for the agent card
// header. It strips the prompt to its first line and bounds its length; the
// precise visible length is fixed at render time so a wide terminal gets a
// longer line.
func truncatePrompt(prompt string) string {
	if idx := strings.IndexByte(prompt, '\n'); idx > 0 {
		prompt = prompt[:idx]
	}
	if len(prompt) > maxStoredAgentTitle {
		prompt = prompt[:maxStoredAgentTitle-3] + "..."
	}
	return prompt
}

// handleAgentToolResult processes an agentToolResultMsg.
func (m *model) handleAgentToolResult(msg agentToolResultMsg) (tea.Model, tea.Cmd) {
	m.invalidatePlanPhases()
	if msg.name == tools.TodoToolName {
		if items, ok := todosFromResult(msg.content); ok {
			m.todos = items
		}
	}
	if m.face != nil {
		m.face.SetMood(MoodProcessing)
	}
	delete(m.statusModel.ActiveTools, msg.name)
	m.statusModel.ActiveTool = ""
	for name := range m.statusModel.ActiveTools {
		m.statusModel.ActiveTool = name
		m.statusModel.ToolStart = m.statusModel.ActiveTools[name]
		break
	}
	m.matrix.feed(msg.name+msg.content, m.mainWidth())
	m.matrix.shiftLeft()
	m.chatModel.TraceLog = append(m.chatModel.TraceLog, traceEntry{
		time:    time.Now(),
		kind:    "tool_result",
		summary: fmt.Sprintf("<<< %s", msg.name),
		detail:  msg.content,
	})
	// toolResultSummary exists to condense raw tool JSON into one line. The
	// grounding result is not raw output — it is already a formatted, one-source-
	// per-line list — so summarizing it would flatten the newlines into spaces
	// and truncate at 120 chars, which ran every source together and cut the last
	// one mid-word.
	content := msg.content
	if msg.name != groundingToolName {
		content = toolResultSummary(msg.content)
	}
	if i := matchToolResultCard(m.chatModel.Messages, msg.id, msg.name); i >= 0 {
		m.chatModel.Messages[i].content = content
		m.chatModel.Messages[i].pendingRefresh = false
		// Bind the card to its background handle when the bash result carries
		// one. The bash:start event that normally stamps agentID travels on a
		// separate channel and can arrive before the card exists, dropping the
		// binding; the result is the reliable place to recover it so a later
		// bash_wait/bash_kill card can still find the command.
		if msg.name == "bash" {
			if handle := bashHandleFromResult(msg.content); handle != "" {
				m.chatModel.Messages[i].agentID = handle
			}
		}
		// A poll names its command in its own result, so a card that had to
		// settle for a bare handle at call time can say what it is polling as
		// soon as the answer lands. bashControlToolIn can only find the command
		// when the bash card that started it is still in this transcript; after a
		// /resume, a compaction, or a lost bash:start binding it is not, and the
		// header read "bash_wait(bg_4)" for the rest of the command's life.
		if isBashControl(msg.name) {
			if header := bashControlHeaderFromResult(msg.content); header != "" {
				m.chatModel.Messages[i].toolIn = header
			}
		}
	}
	m.refreshDiffStats()
	return m, waitForAgent(m.agentCh)
}

// bashControlHeaderFromResult builds the "handle: command" header for a
// bash_wait/bash_kill card out of the poll's own result, which carries both
// (BashStatus.Command). Returns "" when either is missing, so the header the
// card already has survives.
//
// The command is collapsed to one line: a header is one line by construction,
// and a backgrounded heredoc or a multi-line pipeline would otherwise write its
// newlines straight into the card and knock the rail out of its column.
func bashControlHeaderFromResult(content string) string {
	var data map[string]any
	if json.Unmarshal([]byte(content), &data) != nil {
		return ""
	}
	handle, _ := data["handle"].(string)
	command, _ := data["command"].(string)
	if handle == "" || command == "" {
		return ""
	}
	return handle + ": " + collapseToSingleLine(command)
}

// bashHandleFromResult extracts the background handle from a raw bash tool
// result, or "" when the command finished in the foreground (no handle).
func bashHandleFromResult(content string) string {
	var data map[string]any
	if json.Unmarshal([]byte(content), &data) != nil {
		return ""
	}
	h, _ := data["handle"].(string)
	return h
}

// findPollCard returns the index of the card a repeated bash_wait poll should
// refresh in place, or -1 when the poll deserves a card of its own.
//
// The rule is deliberately narrow: only the newest card in the transcript
// qualifies, and only when it polls the same handle. Folding into an older card
// would move fresh output above whatever the model did in between — a card that
// jumps up the scrollback is worse than a duplicate one — and folding across
// handles would merge two commands' windows. Anything the model says or does
// between two polls therefore starts a new card, which is right: that text is
// what makes the second poll a separate beat rather than a repeat.
func findPollCard(messages []message, handle string) int {
	if handle == "" || len(messages) == 0 {
		return -1
	}
	i := len(messages) - 1
	last := messages[i]
	if last.role != "tool" || !isBashPoll(last.tool) || last.agentID != handle {
		return -1
	}
	return i
}

// matchToolResultCard finds the chat card an arriving tool result belongs to,
// or -1 when none is waiting for it.
//
// The call ID is what makes this correct. A model turn routinely emits several
// FunctionCall parts for the same tool in one response — two `read`s, three
// `bash`es, six `edit`s are all ordinary — and ADK runs them concurrently and
// answers with one merged event carrying every response. Picking "the newest
// same-named card with no content yet" therefore handed the first result to the
// last card and the last result to the first, so the user read each call's
// output under the other call's arguments.
//
// Name matching survives as a fallback for cards that carry no ID: the
// synthetic grounding pair, restored transcripts written before IDs were kept,
// and any provider that leaves FunctionCall.ID empty. Unidentified cards are
// preferred there so an ID-less result cannot steal a card that belongs to an
// identified call, but an identified card is still accepted as a last resort
// rather than leaving the result unrendered.
func matchToolResultCard(messages []message, id, name string) int {
	if id != "" {
		if i, claimed := matchToolCardByID(messages, id); i >= 0 || claimed {
			return i
		}
	}
	return matchToolCardByName(messages, name)
}

// matchToolCardByID finds the card waiting on call id, newest first. It reports
// claimed when a card for that id exists but already holds its result — a
// duplicate re-send, which must be dropped rather than fall through to name
// matching and spill onto a different call's card. (-1, false) means no card
// carries the id at all.
func matchToolCardByID(messages []message, id string) (idx int, claimed bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].role != "tool" || messages[i].toolID != id {
			continue
		}
		// pendingRefresh: a repeated poll folded into this card and its
		// result is the one arriving now. The card still shows the previous
		// poll's window — that is the point, it keeps the card from blanking
		// while the poll runs — so the non-empty content must not read as
		// "already answered" here.
		if messages[i].content == "" || messages[i].pendingRefresh {
			return i, false
		}
		claimed = true
	}
	return -1, claimed
}

// matchToolCardByName finds an unanswered card for the named tool, preferring
// an ID-less one so an ID-less result cannot steal a card that belongs to an
// identified call. Returns the newest identified candidate as a last resort,
// or -1 when nothing is waiting.
func matchToolCardByName(messages []message, name string) int {
	fallback := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].role != "tool" || messages[i].tool != name || messages[i].content != "" {
			continue
		}
		if messages[i].toolID == "" {
			return i
		}
		if fallback == -1 {
			fallback = i
		}
	}
	return fallback
}

// bashEventPrefix namespaces live shell-command events on the same channel the
// subagent stream uses, so a command's output cannot be mistaken for a
// subagent's.
const bashEventPrefix = "bash:"

// maxLiveBashEvents caps the events retained per running command. Only the last
// few are ever drawn, and a command that prints for two minutes would otherwise
// grow this without bound behind a window that shows five lines.
const maxLiveBashEvents = 64

// bashControlToolIn builds the header text for a bash_wait/bash_kill card.
//
// A poll's args carry only a handle, which on its own says nothing about what
// is being polled. The original command lives on the bash card the supervisor
// bound to this handle (handleBashEvent stamps it into agentID), so the header
// folds that command in: "bash_wait(bg_1): sleep 10 && echo done" reads far
// better than a bare "bash_wait". Falls back to the handle alone when no card
// is bound — the supervisor may have forgotten the command, or the transcript
// was restored without one.
func (m *model) bashControlToolIn(name string, args map[string]any, fallback string) string {
	handle, _ := args["handle"].(string)
	if handle == "" {
		return fallback
	}
	for i := len(m.chatModel.Messages) - 1; i >= 0; i-- {
		msg := m.chatModel.Messages[i]
		if msg.tool == "bash" && msg.agentID == handle && msg.toolIn != "" {
			return fmt.Sprintf("%s: %s", handle, msg.toolIn)
		}
	}
	return handle
}

// handleBashEvent routes one live event from a running shell command to its
// card.
//
// Binding is by command text on the "start" event, not by position: the model
// can issue several bash calls in one turn, and matching "the most recent bash
// card" would interleave two commands' output into one card.
func (m *model) handleBashEvent(msg agentSubEventMsg) (tea.Model, tea.Cmd) {
	kind := strings.TrimPrefix(msg.kind, bashEventPrefix)

	if kind == "start" {
		if idx := findUnassignedBashCard(m.chatModel.Messages, msg.content); idx >= 0 {
			m.chatModel.Messages[idx].agentID = msg.agentID
		}
		return m, waitForSubEvent(m.cfg.AgentEventCh)
	}

	for i := len(m.chatModel.Messages) - 1; i >= 0; i-- {
		if m.chatModel.Messages[i].tool != "bash" || m.chatModel.Messages[i].agentID != msg.agentID {
			continue
		}
		evs := append(m.chatModel.Messages[i].agentEvents, agentEv{kind: kind, content: msg.content})
		if len(evs) > maxLiveBashEvents {
			evs = evs[len(evs)-maxLiveBashEvents:]
		}
		m.chatModel.Messages[i].agentEvents = evs
		break
	}
	m.chatModel.Scroll = 0
	return m, waitForSubEvent(m.cfg.AgentEventCh)
}

// findUnassignedBashCard returns the newest bash card still waiting for a
// command to claim it, preferring an exact command match.
func findUnassignedBashCard(messages []message, command string) int {
	fallback := -1
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		if msg.tool != "bash" || msg.agentID != "" || msg.content != "" {
			continue
		}
		if msg.toolIn == command {
			return i
		}
		if fallback == -1 {
			fallback = i
		}
	}
	return fallback
}

// handleAgentSubEvent processes an agentSubEventMsg.
func (m *model) handleAgentSubEvent(msg agentSubEventMsg) (tea.Model, tea.Cmd) {
	m.invalidatePlanPhases()
	if strings.HasPrefix(msg.kind, bashEventPrefix) {
		return m.handleBashEvent(msg)
	}
	m.matrix.feed(msg.kind+msg.content, m.mainWidth())
	if msg.kind == "spawn" {
		// Agent IDs from the orchestrator are "<agent-name>-<unix-nano>".
		// Prefer matching the spawn to an unassigned card whose agentType
		// matches the name prefix; fall back to the first unassigned card
		// so legacy single-agent calls still work.
		idx := findUnassignedAgentCard(m.chatModel.Messages, msg.agentID)
		if idx >= 0 {
			m.chatModel.Messages[idx].agentID = msg.agentID
			m.chatModel.Messages[idx].pipelineID = msg.pipelineID
			m.chatModel.Messages[idx].pipelineMode = msg.pipelineMode
			m.chatModel.Messages[idx].pipelineStep = msg.pipelineStep
			m.chatModel.Messages[idx].pipelineTotal = msg.pipelineTotal
		}
	} else {
		for i := len(m.chatModel.Messages) - 1; i >= 0; i-- {
			if (m.chatModel.Messages[i].tool == "agent" || m.chatModel.Messages[i].tool == "subagent") && m.chatModel.Messages[i].agentID == msg.agentID {
				evKind := msg.kind
				if evKind == "text_delta" {
					evKind = "text"
				}
				// Merge consecutive text chunks so streaming deltas render as
				// one growing line instead of a stack of one-char rows.
				evs := m.chatModel.Messages[i].agentEvents
				if evKind == "text" && len(evs) > 0 && evs[len(evs)-1].kind == "text" {
					evs[len(evs)-1].content += msg.content
					m.chatModel.Messages[i].agentEvents = evs
				} else {
					m.chatModel.Messages[i].agentEvents = append(evs, agentEv{
						kind:    evKind,
						content: msg.content,
					})
				}
				break
			}
		}
	}
	m.chatModel.Scroll = 0
	return m, waitForSubEvent(m.cfg.AgentEventCh)
}

// handleAgentDone processes an agentDoneMsg.
func (m *model) handleAgentDone(msg agentDoneMsg) (tea.Model, tea.Cmd) {
	m.resolveApproval(permission.DenyOnce, "")
	m.invalidatePlanPhases()
	m.running = false
	// The turn ended on its own. A first Esc pressed just before it finished must
	// not stay armed and interrupt whatever the user starts next.
	m.escArmedUntil = time.Time{}
	m.agentCancel = nil
	m.matrix.clear()
	m.statusModel.ActiveTool = ""
	m.statusModel.ActiveTools = nil
	if msg.err == nil && m.mode == "plan" && m.planWorktree != nil {
		if err := m.finishPlanWorktree(); err != nil {
			msg.err = fmt.Errorf("finalize PDD worktree: %w", err)
		}
	}
	if msg.err != nil {
		if m.face != nil {
			m.face.SetMood(MoodSad)
		}
		m.chatModel.AppendError(fmt.Sprintf("Error: %v", msg.err))
		// A failed turn is re-sendable: offer the prompt back rather than making
		// the user retype what a connection error threw away. Only a prompt that
		// actually ran is held, so a failure before the first submit stays quiet.
		if m.lastPrompt != "" {
			m.lastPromptFailed = true
			m.chatModel.AppendMeta("Retry with Ctrl+R or /retry")
		}
		m.chatModel.TraceLog = append(m.chatModel.TraceLog, traceEntry{
			time: time.Now(), kind: "error", summary: "Error", detail: msg.err.Error(),
		})
	} else {
		if m.face != nil {
			m.face.SetMood(MoodHappy)
		}
	}
	m.chatModel.Streaming = ""
	m.chatModel.Thinking = ""
	m.agentCh = nil
	m.refreshDiffStats()
	// Every terminal outcome completes the turn, but only a successful turn has
	// returned to an input-ready state. Do not tell lifecycle consumers that a
	// failed or canceled run is awaiting input.
	m.runLifecycleHooks("turn_complete", map[string]any{
		"error": msg.err != nil,
	})
	if msg.err == nil {
		m.runLifecycleHooks("user_input_required", map[string]any{})
	}
	if len(m.pendingPrompts) > 0 {
		return m.startNextPrompt()
	}
	// Last, so a prompt the user queued during the turn runs before the loop
	// spends another turn of its own. A user who typed something is telling the
	// agent what it got wrong; running that first is what keeps the loop
	// convergent instead of merely persistent.
	return m.continueGoalLoop(msg.err)
}

// runLifecycleHooks fires every configured lifecycle hook for the given event,
// passing the event name and data as JSON on stdin. Hooks are best-effort and
// must stay invisible to the TUI, which owns the terminal:
//
//   - Each hook runs on its own goroutine. This is called from Update, and a
//     hook that hangs would otherwise freeze the render loop for its whole
//     timeout (10s by default, per configured hook).
//   - A failure goes to the session log file, never to stderr. Writing to
//     stderr paints raw text over the alternate screen — the Bubble Tea
//     renderer does not know those cells were touched, so the damage persists
//     until a full redraw.
//
// The child's own stdout and stderr are already captured by RunLifecycleHook
// and never reach the terminal.
func (m *model) runLifecycleHooks(event string, data map[string]any) {
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	log := m.cfg.Logger
	for _, h := range m.cfg.LifecycleHooks {
		if h.Event != event {
			continue
		}
		m.enqueueHook(func() {
			if err := extension.RunLifecycleHook(ctx, h, event, data); err != nil {
				log.Errorf("lifecycle hook %q failed for event %q: %v", h.Command, event, err)
			}
		})
	}
}

// hookQueueDepth bounds the backlog of pending lifecycle hooks. A hook that
// blocks for its full timeout while turns keep completing must not grow an
// unbounded queue, so submissions past this depth are dropped and logged.
const hookQueueDepth = 32

// enqueueHook hands a hook to the model's single hook worker, which runs
// submissions one at a time in the order they were queued. Serializing matters
// because the events describe a state machine: turn_complete then
// user_input_required means "done, now waiting", and a hook that maps those
// onto an external status (agtermctl, a notifier) would settle on the wrong
// final state if the two raced.
//
// Only ever called from Update, so the lazy channel init needs no lock.
func (m *model) enqueueHook(fn func()) {
	if m.hookQueue == nil {
		m.hookQueue = make(chan func(), hookQueueDepth)
		ctx := m.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		go func(q <-chan func()) {
			// The queue is never closed — the worker's exit signal is the
			// session context, so a drained queue is not a shutdown.
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-q:
					job()
				}
			}
		}(m.hookQueue)
	}
	select {
	case m.hookQueue <- fn:
	default:
		m.cfg.Logger.Errorf("lifecycle hook dropped: queue full (%d pending)", hookQueueDepth)
	}
}

// finishWarning explains a final event whose finish reason is not a normal
// stop: a refusal, a paused turn, a schema failure or an unrecognized stop
// reason. Partial events and ordinary stops return "". The output-token cap
// has its own warning in the caller.
func finishWarning(ev *session.Event) string {
	if ev == nil || ev.Partial {
		return ""
	}
	raw, _ := ev.CustomMetadata[provider.MetaStopReason].(string)
	details, _ := ev.CustomMetadata[provider.MetaStopDetails].(string)
	var text string
	switch ev.FinishReason {
	case genai.FinishReasonContinuation:
		text = "The model paused the turn (pause_turn) before finishing; ask it to continue."
	case genai.FinishReasonMalformedResponse:
		text = "The model's output did not satisfy the required schema (" + raw + ")."
	case genai.FinishReasonOther:
		if raw == "" {
			return ""
		}
		text = "The model stopped with an unrecognized reason: " + raw + "."
	default:
		return ""
	}
	if details != "" {
		text += " " + details
	}
	return text
}
