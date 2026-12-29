// Package pirpc implements the stdio NDJSON RPC protocol spoken by upstream
// pi's `--mode rpc`, so that the `pi-acp` ACP adapter
// (https://github.com/svkozak/pi-acp) can drive pi-go unmodified.
//
// This is deliberately a compatibility facade, not pi-go's preferred
// integration path. pi-go speaks ACP natively via `pi acp-server`, which needs
// no Node process and no translation layer. Prefer that unless you
// specifically need pi-acp's adapter-side features.
//
// # Wire format
//
// Commands arrive on stdin as newline-delimited JSON objects carrying a
// "type" discriminator and a client-generated "id":
//
//	{"type":"prompt","id":"<uuid>","message":"hello"}
//
// Every command is answered with exactly one response object echoing the id:
//
//	{"type":"response","id":"<uuid>","command":"prompt","success":true}
//
// Any other object written to stdout is treated by the adapter as an
// asynchronous event. Non-JSON stdout lines are tolerated by pi-acp as a
// human-readable "prelude", so stray output is not fatal — but this server
// does not rely on that.
//
// # Turn lifecycle
//
// A prompt is acknowledged immediately and executed on a goroutine, so that
// `abort` remains readable from stdin while the model is streaming. The turn
// emits agent_start, then message_update / tool_execution_* events, and always
// terminates with agent_settled. pi-acp resolves the ACP `session/prompt`
// request on agent_settled and on nothing else, so failing to emit it would
// hang the client forever; Run guarantees it via defer.
package pirpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/logger"
	"github.com/dimetron/pi-go/internal/provider"
	"github.com/dimetron/pi-go/internal/run"
)

// Config holds the stdio RPC server configuration.
type Config struct {
	Agent     *agent.Agent
	SessionID string
	In        io.Reader
	Out       io.Writer
	Log       *logger.Logger
	Model     string

	// Session is the run session the prompts go through. Nil makes the server
	// build one over Agent with no Hub, which has retry, loop recovery and
	// overflow handling but no step budget or steering; production passes a
	// session built from appinit.RunDeps. A session passed in is the caller's
	// to stop.
	Session *run.Session

	// ModelSwitcher builds a replacement LLM for a model name, returning the
	// resolved model and provider. When nil, set_model is rejected rather
	// than silently accepted — a client that believes it switched models but
	// did not is worse than one told the switch is unsupported.
	//
	// providerHint carries the provider the ACP client named ("" if it named
	// none). Honoring it matters: pi-go otherwise infers the provider from
	// the configured default role, which would route e.g. an OpenAI model
	// through Ollama when the default role happens to be an Ollama model.
	ModelSwitcher func(ctx context.Context, modelName, providerHint string) (adkmodel.LLM, string, string, error)
}

// Server serves pi-compatible RPC commands over stdio.
type Server struct {
	agent         *agent.Agent
	sessionID     string
	in            io.Reader
	out           io.Writer
	log           *logger.Logger
	modelSwitcher func(ctx context.Context, modelName, providerHint string) (adkmodel.LLM, string, string, error)

	sess    *run.Session
	ownSess bool
	startMu sync.Mutex
	stopFn  func()

	// model and provider are guarded by mu: set_model mutates them from the
	// read loop while a turn goroutine may be reading them via state().
	model    string
	provider string

	// writeMu serializes stdout writes. The turn goroutine and the command
	// read loop both emit, and interleaved NDJSON would be unparseable.
	writeMu sync.Mutex

	mu sync.Mutex
	// submitted and ended count prompts handed to the session and turns it
	// finished; the difference is what is running or queued.
	submitted, started, ended int
	turnEnds                  int      // turn ends the pump has read, counted or not
	drop                      *dropped // an abort whose dropped prompts are not settled yet
	// submitMu makes counting and queueing a prompt one step; see abort. It is
	// taken before mu.
	submitMu sync.Mutex
	// steeringMode and followUpMode are the pi queue modes: "all" or
	// "one-at-a-time". In one-at-a-time steering only one steer is with the
	// session at a time; the rest wait in steerQ.
	steeringMode, followUpMode string
	steerQ                     []string
	steerInFlight              bool
	// toolSeq names tool calls the model did not assign an ID to.
	toolSeq int
}

// Queue modes of the set_steering_mode and set_follow_up_mode commands.
const (
	modeAll        = "all"
	modeOneAtATime = "one-at-a-time"
)

// NewServer creates a stdio RPC server.
func NewServer(cfg Config) *Server {
	return &Server{
		agent:         cfg.Agent,
		sessionID:     cfg.SessionID,
		in:            cfg.In,
		out:           cfg.Out,
		log:           cfg.Log,
		model:         cfg.Model,
		modelSwitcher: cfg.ModelSwitcher,
		sess:          cfg.Session,

		steeringMode: modeOneAtATime,
		followUpMode: modeOneAtATime,
	}
}

// command is one inbound request. Fields are a union over every command type;
// only those relevant to the discriminator are populated.
type command struct {
	Type string `json:"type"`
	ID   string `json:"id"`

	Message            string `json:"message"`
	Provider           string `json:"provider"`
	ModelID            string `json:"modelId"`
	Level              string `json:"level"`
	Mode               string `json:"mode"`
	Enabled            bool   `json:"enabled"`
	Name               string `json:"name"`
	CustomInstructions string `json:"customInstructions"`
	OutputPath         string `json:"outputPath"`
	SessionPath        string `json:"sessionPath"`
}

// response is the reply to a command. Exactly one is sent per command.
type response struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"`
	Command string `json:"command"`
	Success bool   `json:"success"`
	Data    any    `json:"data,omitempty"`
	Error   string `json:"error,omitempty"`
}

// maxCommandBytes bounds a single command line. Prompts carry whole files, so
// the default bufio.Scanner limit of 64KiB is far too small.
const maxCommandBytes = 32 << 20

// Run reads commands until stdin closes or ctx is canceled.
//
// Input is scanned line-by-line rather than streamed through a json.Decoder:
// a decoder cannot resynchronize after a syntax error, so one malformed line
// would spin forever. Framing is newline-delimited by definition here, which
// makes each line independently recoverable.
func (s *Server) Run(ctx context.Context) error {
	defer s.close()

	sc := bufio.NewScanner(s.in)
	sc.Buffer(make([]byte, 0, 64<<10), maxCommandBytes)

	// The scan runs on its own goroutine so a canceled ctx (SIGTERM, SIGHUP)
	// ends Run even while stdin is idle; the goroutine is left behind blocked
	// on stdin, which the process exit reaps.
	lines := make(chan []byte)
	var scanErr error
	go func() {
		defer close(lines)
		for sc.Scan() {
			b := append([]byte(nil), sc.Bytes()...)
			select {
			case lines <- b:
			case <-ctx.Done():
				return
			}
		}
		scanErr = sc.Err()
	}()

	for {
		var raw []byte
		select {
		case <-ctx.Done():
			return nil
		case b, ok := <-lines:
			if !ok {
				goto eof
			}
			raw = b
		}
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		var cmd command
		if err := json.Unmarshal(line, &cmd); err != nil {
			// Not fatal: the adapter may be a version we do not expect.
			// Report and keep serving.
			s.reply(response{Command: "", Error: "malformed command: " + err.Error()})
			continue
		}
		s.dispatch(ctx, cmd)
	}
eof:
	if err := scanErr; err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("reading commands: %w", err)
	}
	// stdin closed: let the prompts already accepted finish, so a client that
	// writes its commands and closes the pipe still gets its answers.
	s.startMu.Lock()
	started := s.stopFn != nil
	s.startMu.Unlock()
	if started {
		select {
		case <-s.sess.Idle():
		case <-ctx.Done():
			s.sess.Stop(run.StopUser)
		}
		s.awaitSettled()
	}
	return nil
}

// ensureSession makes sure the server has a run session and renders its events,
// building both on first use: a server that is never given a prompt needs
// neither.
func (s *Server) ensureSession() error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.stopFn != nil {
		return nil
	}
	if s.sess == nil {
		sess, err := run.New(run.Config{Agent: s.agent, SessionID: s.sessionID})
		if err != nil {
			return fmt.Errorf("starting run session: %w", err)
		}
		s.sess, s.ownSess = sess, true
	}
	events, detach := s.sess.Subscribe()
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		s.pump(events)
	}()
	s.stopFn = func() {
		if s.ownSess {
			// Ending the session delivers what is queued, then closes the
			// stream, so the last events still reach the wire.
			s.sess.Stop(run.StopShutdown)
		} else {
			detach()
		}
		<-pumped
		detach()
	}
	return nil
}

// awaitSettled waits, briefly, until the pump has put the settle of every
// finished turn on the wire: the session goes idle before its last events have
// been delivered to the subscriber.
func (s *Server) awaitSettled() {
	for range 1000 {
		s.mu.Lock()
		done := s.ended >= s.submitted
		s.mu.Unlock()
		if done {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// close detaches from the session, waits for what was emitted to reach the
// wire, and stops a session the server built itself.
func (s *Server) close() {
	s.startMu.Lock()
	stop := s.stopFn
	s.startMu.Unlock()
	if stop != nil {
		stop()
	}
}

// dispatch answers one command. Everything except prompt is fast enough to
// handle inline; prompt runs on its own goroutine so abort stays responsive.
func (s *Server) dispatch(ctx context.Context, cmd command) {
	switch cmd.Type {
	case "prompt", "follow_up":
		if cmd.Message == "" {
			s.reply(response{ID: cmd.ID, Command: cmd.Type, Error: "message is required"})
			return
		}
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true})
		s.submitPrompt(cmd.Message, run.FollowUp)

	case "steer":
		if cmd.Message == "" {
			s.reply(response{ID: cmd.ID, Command: cmd.Type, Error: "message is required"})
			return
		}
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true})
		s.steer(cmd.Message)

	case "abort":
		// Acknowledge before stopping. The pump emits agent_end and
		// agent_settled as soon as the stopped turn reports, so replying
		// afterwards races it: the response could land after agent_settled and
		// a client that resolves the turn on agent_settled would then see a
		// stray reply, and the turn's event stream would no longer end with
		// its terminator. emit serializes writers, so once reply has returned
		// the response is on the wire ahead of anything the stop triggers.
		// A turn that finishes on its own in this same instant can still
		// settle first, but that is an abort of a turn that was already over
		// -- the same shape as an abort with nothing running -- so the reply
		// trailing its terminator is correct there.
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true})
		s.abort()

	case "get_state":
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true, Data: s.state()})

	case "get_available_models":
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true, Data: availableModels()})

	case "get_session_stats":
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true, Data: s.state()})

	case "get_commands":
		// pi-acp merges its own built-ins into whatever we return, so an
		// empty list still yields a usable slash-command menu.
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true,
			Data: map[string]any{"commands": []any{}}})

	case "get_messages":
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true,
			Data: map[string]any{"messages": []any{}}})

	case "set_model":
		if err := s.setModel(ctx, cmd.ModelID, cmd.Provider); err != nil {
			s.reply(response{ID: cmd.ID, Command: cmd.Type, Error: err.Error()})
			return
		}
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true, Data: s.state()})

	case "set_steering_mode", "set_follow_up_mode":
		if cmd.Mode != modeAll && cmd.Mode != modeOneAtATime {
			s.reply(response{ID: cmd.ID, Command: cmd.Type,
				Error: fmt.Sprintf("mode must be %q or %q", modeAll, modeOneAtATime)})
			return
		}
		s.setQueueMode(cmd.Type == "set_steering_mode", cmd.Mode)
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true, Data: s.state()})

	case "set_thinking_level",
		"set_auto_compaction", "set_session_name", "switch_session", "compact":
		// Accepted so the adapter's slash commands do not error. These map to
		// pi features pi-go either handles internally or does not expose yet.
		s.reply(response{ID: cmd.ID, Command: cmd.Type, Success: true, Data: s.state()})

	case "export_html":
		s.reply(response{ID: cmd.ID, Command: cmd.Type,
			Error: "export_html is not supported by pi-go"})

	default:
		s.reply(response{ID: cmd.ID, Command: cmd.Type,
			Error: "unknown command: " + cmd.Type})
	}
}

// submitPrompt hands a prompt to the run session. A prompt that arrives while
// a turn runs is queued behind it and gets its own agent_start .. agent_settled.
// When the session refuses it the turn is closed at once: pi-acp resolves the
// ACP request on agent_settled, so a refused prompt must still settle.
func (s *Server) submitPrompt(message string, d run.Delivery) {
	if err := s.ensureSession(); err != nil {
		s.emit(map[string]any{"type": "agent_start"})
		s.emitError(err)
		s.settle()
		return
	}
	// With submitMu, abort sees a prompt either both counted and queued or
	// neither, so what it settles is what the session dropped.
	s.submitMu.Lock()
	s.mu.Lock()
	s.submitted++
	s.mu.Unlock()
	err := s.sess.Submit(run.Input{Text: message}, d)
	s.submitMu.Unlock()
	if err != nil {
		s.mu.Lock()
		s.submitted--
		s.mu.Unlock()
		s.emit(map[string]any{"type": "agent_start"})
		s.emitError(err)
		s.settle()
	}
}

// settle ends one turn on the wire.
func (s *Server) settle() {
	s.emit(map[string]any{"type": "agent_end"})
	s.emit(map[string]any{"type": "agent_settled"})
}

// steer sends text to the running turn, to reach the model at its next step
// without canceling running tools. With no turn running it starts one. In
// one-at-a-time mode only one steer is with the session at a time.
func (s *Server) steer(text string) {
	if err := s.ensureSession(); err != nil {
		s.emitError(err)
		return
	}
	s.mu.Lock()
	if s.steeringMode == modeOneAtATime && s.steerInFlight {
		s.steerQ = append(s.steerQ, text)
		s.mu.Unlock()
		return
	}
	s.steerInFlight = s.steeringMode == modeOneAtATime
	idle := s.submitted == s.ended
	if idle {
		s.submitted++
		s.steerInFlight = false
	}
	s.mu.Unlock()
	if err := s.sess.Submit(run.Input{Text: text}, run.Steer); err != nil {
		s.mu.Lock()
		s.steerInFlight = false
		if idle {
			s.submitted--
		}
		s.mu.Unlock()
		s.emitError(err)
	}
}

// nextSteer submits the next held steer once the previous one reached the model.
func (s *Server) nextSteer() {
	s.mu.Lock()
	s.steerInFlight = false
	if len(s.steerQ) == 0 {
		s.mu.Unlock()
		return
	}
	text := s.steerQ[0]
	s.steerQ = s.steerQ[1:]
	s.steerInFlight = true
	s.mu.Unlock()
	if err := s.sess.Submit(run.Input{Text: text}, run.Steer); err != nil {
		s.mu.Lock()
		s.steerInFlight = false
		s.mu.Unlock()
		s.emitError(err)
	}
}

// flushSteers sends the held steers as follow-ups once the turn ended: they
// found no next step to reach.
func (s *Server) flushSteers() {
	s.mu.Lock()
	q := s.steerQ
	s.steerQ = nil
	s.steerInFlight = false
	s.mu.Unlock()
	for _, text := range q {
		s.submitPrompt(text, run.FollowUp)
	}
}

// abort stops the running turn. The session drops queued prompts with it, so
// the ones that will never start are settled here once the running turn has
// reported (see pump).
func (s *Server) abort() {
	s.mu.Lock()
	s.steerQ, s.steerInFlight = nil, false
	s.mu.Unlock()
	if s.ensureSession() != nil {
		return
	}
	// Prompts submitted so far either began (the pump settles each when it
	// reads its end) or were just dropped. The dropped ones are settled once
	// the pump has caught up with the turns that began: the event stream lags,
	// and settling earlier would put their agent_settled before its agent_start.
	// A prompt accepted after this is not part of the abort.
	s.submitMu.Lock()
	s.sess.Stop(run.StopUser)
	begun := s.sess.Begun()
	s.mu.Lock()
	s.drop = &dropped{upTo: s.submitted, afterTurn: begun}
	s.mu.Unlock()
	s.submitMu.Unlock()
	s.settleDropped()
}

// dropped says which prompts an abort took off the queue: those counted up to
// upTo that have not been settled when afterTurn turns have ended.
type dropped struct{ upTo, afterTurn int }

// settleDropped settles the prompts the last abort dropped, once every turn
// that had begun by then has ended on the wire.
func (s *Server) settleDropped() {
	s.mu.Lock()
	if s.drop == nil || s.turnEnds < s.drop.afterTurn {
		s.mu.Unlock()
		return
	}
	n := max(0, s.drop.upTo-s.ended)
	s.ended += n
	s.started = max(s.started, s.ended) // they will never start
	s.drop = nil
	s.mu.Unlock()
	for range n {
		s.settle()
	}
}

func (s *Server) setQueueMode(steering bool, mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if steering {
		s.steeringMode = mode
	} else {
		s.followUpMode = mode
	}
}

// pump renders the run session's events as pi events until the stream closes.
// It always settles a turn: pi-acp resolves the prompt on agent_settled and on
// nothing else.
func (s *Server) pump(events <-chan run.Event) {
	var dedup agent.StreamDedup
	for ev := range events {
		if text, ok := run.NoticeText(ev); ok {
			if s.log != nil {
				s.log.Info(text)
			}
			s.emitDelta("text_delta", "\n\n"+text+"\n")
			continue
		}
		switch ev.Kind {
		case run.KindInput:
			dedup = agent.StreamDedup{}
			if ev.Synthetic {
				continue
			}
			if s.log != nil {
				s.log.UserMessage(ev.Text)
			}
			s.mu.Lock()
			s.started++
			// A steer the session ran as its own input was never counted.
			s.submitted = max(s.submitted, s.started)
			s.mu.Unlock()
			s.emit(map[string]any{"type": "agent_start"})
		case run.KindBoundary:
			dedup = agent.StreamDedup{}
		case run.KindSteered:
			s.nextSteer()
		case run.KindEvent:
			if ev.Session.Content == nil {
				continue
			}
			dedup.BeginEvent(ev.Session)
			for _, part := range ev.Session.Content.Parts {
				s.emitPart(ev.Session, part, &dedup)
			}
		case run.KindTurnEnd:
			// A turn the session started itself (a background result) was
			// never counted, so there may be nothing to settle.
			s.mu.Lock()
			settled := s.ended >= s.submitted
			if !settled {
				s.ended++
			}
			s.mu.Unlock()
			if !settled {
				if ev.Err != nil {
					s.emitError(ev.Err)
				}
				s.settle()
				s.flushSteers()
			}
			s.mu.Lock()
			s.turnEnds++
			s.mu.Unlock()
			s.settleDropped()
		}
	}
}

// emitPart streams one content part: thinking or assistant text, a tool call,
// and a tool result. A part the dedup filter rejects is dropped whole, which
// is what the inline `continue` did before.
func (s *Server) emitPart(ev *session.Event, part *genai.Part, dedup *agent.StreamDedup) {
	switch {
	case part.Text != "" && ev.Content.Role == "thinking":
		s.emitDelta("thinking_delta", part.Text)
		if s.log != nil {
			s.log.Thinking(ev.Author, part.Text)
		}
	case part.Text != "":
		if dedup.SkipText(ev) {
			return
		}
		s.emitDelta("text_delta", part.Text)
		if s.log != nil {
			s.log.LLMText(ev.Author, part.Text)
		}
	}

	if fc := part.FunctionCall; fc != nil {
		s.emitToolCall(ev.Author, fc)
	}

	if fr := part.FunctionResponse; fr != nil {
		s.emitToolResult(ev.Author, fr)
	}
}

// emitToolCall opens a tool card on the adapter side.
func (s *Server) emitToolCall(author string, fc *genai.FunctionCall) {
	s.emit(map[string]any{
		"type":       "tool_execution_start",
		"toolCallId": s.toolCallID(fc.ID, fc.Name),
		"toolName":   fc.Name,
		"args":       fc.Args,
	})
	if s.log != nil {
		s.log.ToolCall(author, fc.Name, fc.Args)
	}
}

// emitToolResult closes the tool card opened by emitToolCall.
func (s *Server) emitToolResult(author string, fr *genai.FunctionResponse) {
	s.emit(map[string]any{
		"type":       "tool_execution_end",
		"toolCallId": s.toolCallID(fr.ID, fr.Name),
		"result":     fr.Response,
		"isError":    false,
	})
	if s.log != nil {
		if b, mErr := json.Marshal(fr.Response); mErr == nil {
			s.log.ToolResult(author, fr.Name, string(b))
		}
	}
}

// toolCallID returns the model-assigned call id, or a synthesized stable one
// when the provider omitted it. tool_execution_start and _end must agree or
// pi-acp cannot pair them into a single tool card.
func (s *Server) toolCallID(id, name string) string {
	if id != "" {
		return id
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toolSeq++
	return name + "-" + strconv.Itoa(s.toolSeq)
}

// emitDelta sends one assistant streaming chunk.
func (s *Server) emitDelta(kind, text string) {
	s.emit(map[string]any{
		"type": "message_update",
		"assistantMessageEvent": map[string]any{
			"type":  kind,
			"delta": text,
		},
	})
}

// emitError surfaces a run failure as assistant text. pi has no dedicated
// error event that pi-acp renders, so text is the only visible channel.
func (s *Server) emitError(err error) {
	if s.log != nil {
		s.log.Error(err.Error())
	}
	s.emitDelta("text_delta", "\n\nError: "+err.Error()+"\n")
}

// setModel swaps the running agent's LLM, the same way the TUI's /model does:
// build a replacement LLM, then rebuild the agent around it. The change takes
// effect on the next turn.
//
// Every failure path returns an error rather than a success response. An ACP
// client that believes it switched models but did not is worse than one told
// the switch failed — GoLand and Zed both render the selection optimistically.
func (s *Server) setModel(ctx context.Context, modelName, providerHint string) error {
	if modelName == "" {
		return errors.New("modelId is required")
	}
	if s.modelSwitcher == nil || s.agent == nil {
		return errors.New("model switching is unavailable in this session")
	}

	// RebuildWithModel replaces the agent's LLM wholesale; doing that under a
	// streaming turn would swap the model mid-response. The TUI refuses for
	// the same reason.
	s.mu.Lock()
	running := s.submitted > s.ended
	s.mu.Unlock()
	if running {
		return errors.New("cannot switch model while a turn is running")
	}

	llm, name, providerName, err := s.modelSwitcher(ctx, modelName, providerHint)
	if err != nil {
		return fmt.Errorf("switching to %q: %w", modelName, err)
	}
	if err := s.agent.RebuildWithModel(llm); err != nil {
		return fmt.Errorf("rebuilding agent for %q: %w", name, err)
	}

	s.mu.Lock()
	s.model, s.provider = name, providerName
	s.mu.Unlock()

	if s.log != nil {
		s.log.Info("acp: switched model to " + name + " (provider: " + providerName + ")")
	}
	return nil
}

// state reports session identity and token/cost counters. pi-acp reads
// sessionId and sessionFile from this for its session map, and the tokens
// block for /session.
func (s *Server) state() map[string]any {
	s.mu.Lock()
	model, providerName := s.model, s.provider
	steering, followUp := s.steeringMode, s.followUpMode
	streaming := s.submitted > s.ended
	s.mu.Unlock()

	st := map[string]any{
		"sessionId":     s.sessionID,
		"model":         model,
		"provider":      providerName,
		"steeringMode":  steering,
		"followUpMode":  followUp,
		"isStreaming":   streaming,
		"totalMessages": 0,
		"cost":          0,
		"tokens": map[string]any{
			"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "total": 0,
		},
	}
	// Only advertise a session file that exists — pi-acp persists it into its
	// session map, and a bogus path would make session/load unresolvable.
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".pi-go", "sessions", s.sessionID+".jsonl")
		if _, statErr := os.Stat(p); statErr == nil {
			st["sessionFile"] = p
		}
	}
	return st
}

// modelEntry is one entry of the get_available_models catalog. pi-acp reads
// id and provider from each entry when resolving /model selections.
type modelEntry struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

// availableModels lists pi-go's known models. pi-acp treats an empty list as
// "unauthenticated" and refuses to create a session, so this must never be
// empty; the catalog is static and needs no network call.
func availableModels() map[string]any {
	models := make([]modelEntry, 0, 64)
	for prov, names := range provider.KnownModels {
		for _, n := range names {
			models = append(models, modelEntry{ID: n, Name: n, Provider: prov})
		}
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Provider != models[j].Provider {
			return models[i].Provider < models[j].Provider
		}
		return models[i].ID < models[j].ID
	})
	return map[string]any{"models": models}
}

// reply writes a response, defaulting the envelope fields.
func (s *Server) reply(r response) {
	r.Type = "response"
	if r.Error != "" {
		r.Success = false
	}
	s.emit(r)
}

// emit writes one NDJSON object to stdout.
func (s *Server) emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = s.out.Write(append(b, '\n'))
}
