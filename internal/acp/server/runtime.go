package server

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	acp "github.com/coder/acp-go-sdk"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	adkmodel "google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/acp/server/adapter"
	piagent "github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/appinit"
	"github.com/dimetron/pi-go/internal/autocompact"
	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/ctxwindow"
	"github.com/dimetron/pi-go/internal/gitroot"
	"github.com/dimetron/pi-go/internal/guardrail"
	"github.com/dimetron/pi-go/internal/lsp"
	"github.com/dimetron/pi-go/internal/memory"
	"github.com/dimetron/pi-go/internal/otel"
	"github.com/dimetron/pi-go/internal/provider"
	"github.com/dimetron/pi-go/internal/run"
	pisession "github.com/dimetron/pi-go/internal/session"
	"github.com/dimetron/pi-go/internal/subagent"
	"github.com/dimetron/pi-go/internal/tools"
)

// getwd wraps os.Getwd so tests can inject failures.
var getwd = os.Getwd

// RuntimeConfig controls how the ACP prompt handler resolves and builds the pi runtime.
type RuntimeConfig struct {
	Model           string
	BaseURL         string
	Headers         []string
	Insecure        bool
	System          string
	Version         string
	LoadConfig      func() (config.Config, error)
	SandboxRootFunc func(turn PromptTurn) string
	// KagentTools adds the kagent control-plane tools (list/create/call agent
	// instances) to every session this handler builds. It is on for the A2A
	// harness server, which runs inside a kagent cluster, and off for an
	// editor's ACP backend, which does not.
	KagentTools bool
	// SessionService, when set, persists each ACP session's transcript under
	// its ACP session id (see StoreSessionID), so a session survives the
	// process that started it: the next process to see the same id — after
	// an editor restart, or after Substrate replaces an actor — continues
	// the conversation instead of starting over. Nil keeps transcripts in
	// memory for the life of the process.
	SessionService adksession.Service
}

// piSessionState caches the per-ACP-session pi runtime so all turns within one
// session share a single agent instance and its conversation history.
type piSessionState struct {
	mu          sync.Mutex // serializes turns, which share the agent and bash output sink
	agent       *piagent.Agent
	sess        *run.Session // drives every turn: retry, budget, loop and overflow recovery
	sessionID   string       // ADK session ID — reused across turns for history continuity
	streamProxy *streamProxy
	bashSup     *tools.BashSupervisor
	approver    *acpApprover
	// background holds results of background subagents that finish between
	// prompts (nil when the session has no subagent tool); they are put in
	// front of the next prompt.
	background *tools.BackgroundRegistry
	cleanup    func()
}

// streamProxy implements extension.ToolCallReporter and forwards to the
// current turn's adapter.Stream. It is swapped at the start of each turn so
// tool-call events always reach the active ACP updater.
type streamProxy struct {
	mu sync.Mutex
	s  *adapter.Stream
}

func (p *streamProxy) swap(s *adapter.Stream) {
	p.mu.Lock()
	p.s = s
	p.mu.Unlock()
}

func (p *streamProxy) OnToolStart(ctx context.Context, name string, args map[string]any) (string, error) {
	p.mu.Lock()
	s := p.s
	p.mu.Unlock()
	if s == nil {
		return "", nil
	}
	return s.OnToolStart(ctx, name, args)
}

func (p *streamProxy) OnToolEnd(ctx context.Context, callID string, args map[string]any, result any, runErr error) error {
	p.mu.Lock()
	s := p.s
	p.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.OnToolEnd(ctx, callID, args, result, runErr)
}

// beginTurnStream connects the session's shared callbacks to one active ACP
// turn. Call the returned function before releasing the session turn lock.
func (p *piSessionState) beginTurnStream(ctx context.Context, stream *adapter.Stream) func() {
	p.streamProxy.swap(stream)
	p.bashSup.SetSink(func(execID, kind, content string) {
		_ = stream.OnBashOutput(ctx, execID, kind, content)
	})
	return func() {
		p.bashSup.SetSink(nil)
		p.streamProxy.swap(nil)
	}
}

// NewPromptHandler returns a real pi-backed ACP prompt handler. It maintains a
// per-ACP-session cache so the pi agent (and its ADK session history) is reused
// across turns rather than re-created on every prompt.
func NewPromptHandler(rt RuntimeConfig) PromptHandler {
	var mu sync.Mutex
	sessions := map[string]*piSessionState{}

	return promptHandler(func(ctx context.Context, turn PromptTurn) (*piSessionState, error) {
		mu.Lock()
		ps := sessions[turn.SessionID]
		mu.Unlock()
		if ps != nil {
			return ps, nil
		}
		ps, err := initPiSessionState(ctx, rt, turn)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		sessions[turn.SessionID] = ps
		mu.Unlock()
		return ps, nil
	})
}

// NewPromptHandlerFor serves every turn from one prepared agent and run
// session, for callers that build their own runtime (embedding, tests). deps
// carries the Hub the agent was built with; nil gives the session no Hub.
func NewPromptHandlerFor(ag *piagent.Agent, sessionID string, deps *appinit.RunDeps) (PromptHandler, error) {
	sess, err := deps.NewSession(ag, sessionID)
	if err != nil {
		return nil, err
	}
	ps := &piSessionState{
		agent: ag, sess: sess, sessionID: sessionID,
		streamProxy: &streamProxy{}, bashSup: tools.NewBashSupervisor(),
	}
	return promptHandler(func(context.Context, PromptTurn) (*piSessionState, error) { return ps, nil }), nil
}

// promptHandler runs a turn on the session state state returns for it.
func promptHandler(state func(context.Context, PromptTurn) (*piSessionState, error)) PromptHandler {
	return func(ctx context.Context, turn PromptTurn) (PromptResult, error) {
		ps, err := state(ctx, turn)
		if err != nil {
			return PromptResult{}, err
		}

		ps.mu.Lock()
		defer ps.mu.Unlock()

		// Fresh stream per turn so tool-call IDs and text are isolated.
		stream := adapter.New(turn.Updater)
		finishTurn := ps.beginTurnStream(ctx, stream)
		defer finishTurn()
		if ps.approver != nil {
			ps.approver.swap(turn.Updater)
			defer ps.approver.swap(nil)
		}

		return runPromptTurn(ctx, turn, ps, stream)
	}
}

// initPiSessionState initializes the pi runtime for a new ACP session.
// Resources (sandbox, LSP, orchestrator) are owned by the returned state and
// released via its cleanup function when the ACP server exits.
func initPiSessionState(ctx context.Context, rt RuntimeConfig, turn PromptTurn) (*piSessionState, error) {
	cwd := turn.CWD
	if strings.TrimSpace(cwd) == "" {
		wd, err := getwd()
		if err != nil {
			return nil, fmt.Errorf("getting working directory: %w", err)
		}
		cwd = wd
	}

	ctx, span := otel.Tracer("acp-server").Start(ctx, "acp.InitSession")
	span.SetAttributes(
		attribute.String("session.id", turn.SessionID),
		attribute.String("session.cwd", cwd),
	)
	defer span.End()

	cfg, err := loadSessionConfig(rt, cwd)
	if err != nil {
		return nil, err
	}

	llm, providerName, tokenTracker, err := buildSessionLLM(ctx, rt, cfg)
	if err != nil {
		return nil, err
	}

	// The run session's Hub writes steer messages through the session service,
	// so the agent and the Hub must share one. Without a persistent service
	// each ACP session keeps its own in-memory transcript.
	sessionSvc := rt.SessionService
	if sessionSvc == nil {
		sessionSvc = adksession.InMemoryService()
	}
	res, err := buildSessionResources(ctx, rt, cfg, sessionSvc, turn, cwd, providerName, llm, span)
	if err != nil {
		return nil, err
	}

	instruction := resolveInstruction(rt, os.Getenv)

	ag, err := piagent.New(piagent.Config{
		Model:                llm,
		Tools:                res.runtime.Tools,
		Toolsets:             res.runtime.Toolsets,
		Instruction:          instruction,
		SessionService:       sessionSvc,
		WorkingDir:           cwd,
		Version:              rt.Version,
		BeforeToolCallbacks:  res.runtime.BeforeTool,
		AfterToolCallbacks:   res.runtime.AfterTool,
		BeforeModelCallbacks: res.runtime.BeforeModel,
		AfterModelCallbacks:  res.runtime.AfterModel,
	})
	if err != nil {
		res.cleanup()
		return nil, fmt.Errorf("creating agent: %w", err)
	}

	sessionID, resumed, err := openPiSession(ctx, rt, ag, turn.SessionID)
	if err != nil {
		res.cleanup()
		return nil, err
	}
	span.SetAttributes(attribute.Bool("session.resumed", resumed))
	res.memory.arm(ctx, sessionID)

	res.runtime.Run.Compact = autocompact.ForceCompact(
		installAutoCompact(ctx, rt, cfg, ag, llm, tokenTracker, res.runtime.Deduper))

	sess, err := res.runtime.Run.NewSession(ag, sessionID)
	if err != nil {
		res.cleanup()
		return nil, fmt.Errorf("starting run session: %w", err)
	}
	cleanup := res.cleanup
	return &piSessionState{
		agent:       ag,
		sess:        sess,
		sessionID:   sessionID,
		streamProxy: res.proxy,
		bashSup:     res.bashSup,
		approver:    res.approver,
		background:  res.runtime.Background,
		cleanup: func() {
			sess.Shutdown(run.ShutdownWait)
			cleanup()
		},
	}, nil
}

// installAutoCompact wires the two-stage compaction hook onto an ACP session.
//
// An ACP session is the longest-lived shape pi-go runs in — an editor holds one
// open across many turns, and every turn re-sends the whole transcript — so it
// is the path that most needs the history rewritten out from under it. It is
// also the path that went without: the hook used to live in internal/cli and
// nothing outside that package could reach it.
//
// Compaction rewrites the persisted transcript, so it needs the file-backed
// session service. Under an in-memory service there is no stored history to
// rewrite and the hook is left off; BuildHook returns nil for that, and for a
// tracker that never learned the model's context window.
func installAutoCompact(
	ctx context.Context,
	rt RuntimeConfig,
	cfg config.Config,
	ag *piagent.Agent,
	llm adkmodel.LLM,
	tracker *guardrail.Tracker,
	deduper *tools.ResultDeduper,
) autocompact.Deps {
	svc, _ := rt.SessionService.(*pisession.FileService)
	deps := autocompact.Deps{
		SessionSvc:    svc,
		Tracker:       tracker,
		Deduper:       deduper,
		Cfg:           autocompact.ConfigFrom(cfg),
		SummarizerLLM: llm,
		// No session logger on this path, and stdout belongs to the ACP wire
		// protocol, so the notice goes to slog like the rest of the server's
		// diagnostics.
		Notify: func(msg string) {
			slog.InfoContext(ctx, "acp-server: auto-compact", "outcome", msg)
		},
	}
	if hook := autocompact.BuildHook(deps); hook != nil {
		ag.SetPreTurnHook(hook)
	}
	return deps
}

// openPiSession settles the ADK session a turn runs in and reports whether it
// carried history. With a persistent service the transcript lives under the
// ACP session id, so an id seen before — by an earlier process, or by the CLI
// — resumes where it left off. Without one every ACP session starts a fresh
// in-memory transcript.
func openPiSession(ctx context.Context, rt RuntimeConfig, ag *piagent.Agent, acpSessionID string) (sessionID string, resumed bool, err error) {
	if rt.SessionService == nil {
		sid, _, err := ag.CreateSession(ctx)
		if err != nil {
			return "", false, fmt.Errorf("creating session: %w", err)
		}
		return sid, false, nil
	}
	sid := StoreSessionID(acpSessionID)
	resumed, err = ag.OpenSession(ctx, sid)
	if err != nil {
		return "", false, fmt.Errorf("opening session: %w", err)
	}
	return sid, resumed, nil
}

// loadSessionConfig loads the pi config for the session's working directory and
// applies the runtime's model override.
func loadSessionConfig(rt RuntimeConfig, cwd string) (config.Config, error) {
	loadConfig := rt.LoadConfig
	if loadConfig == nil {
		loadConfig = func() (config.Config, error) { return config.LoadFrom(cwd) }
	}
	cfg, err := loadConfig()
	if err != nil {
		return config.Config{}, fmt.Errorf("loading config: %w", err)
	}
	if rt.Model != "" {
		if cfg.Roles == nil {
			cfg.Roles = map[string]config.RoleConfig{}
		}
		cfg.Roles["default"] = config.RoleConfig{Model: rt.Model}
	}
	return cfg, nil
}

// buildSessionLLM resolves the default role to a provider and returns a
// token-guarded LLM for it, along with the name of the provider it resolved to
// — callbacks built alongside the agent need it to know what the wire format
// can carry — and the guardrail tracker guarding it.
//
// The tracker is returned rather than kept private because auto-compaction
// reads the live context size from it. An ACP session that dropped it on the
// floor could still meter tokens, but nothing could tell when the transcript
// had outgrown the window.
func buildSessionLLM(ctx context.Context, rt RuntimeConfig, cfg config.Config) (adkmodel.LLM, string, *guardrail.Tracker, error) {
	modelName, providerName, advisorModel, advisorMaxUses, advisorCaching, err := cfg.ResolveRole("default")
	if err != nil {
		return nil, "", nil, fmt.Errorf("resolving model role: %w", err)
	}

	info, baseURL, err := resolveSessionProvider(cfg, rt.BaseURL, modelName, providerName)
	if err != nil {
		return nil, "", nil, err
	}

	apiKey := config.APIKeys()[info.Provider]
	if err := checkProviderCredentials(info, apiKey, baseURL); err != nil {
		return nil, "", nil, err
	}

	baseURL, err = resolveOllamaBaseURL(info, apiKey, baseURL)
	if err != nil {
		return nil, "", nil, err
	}

	llm, err := provider.NewLLM(ctx, info, apiKey, baseURL, cfg.ThinkingLevel, &provider.LLMOptions{
		ExtraHeaders:    mergeExtraHeaders(cfg.ExtraHeaders, rt.Headers),
		InsecureSkipTLS: cfg.InsecureSkipTLS || rt.Insecure,
		AdvisorModel:    advisorModel,
		AdvisorMaxUses:  advisorMaxUses,
		AdvisorCaching:  advisorCaching,
		// Paced like the CLI's clients, and against the same shared budget:
		// an editor driving pi-go over ACP spends from the same provider quota
		// as a terminal session, so leaving this path unpaced would let the
		// two of them exhaust a window neither could see the other filling.
		RateLimit: cfg.ResolveRateLimits(info.Provider, info.Model),
	})
	if err != nil {
		return nil, "", nil, fmt.Errorf("creating LLM provider: %w", err)
	}

	tokenTracker := guardrail.New(cfg.MaxDailyTokens)
	tokenTracker.SetContextWindowSize(ctxwindow.Resolve(ctx, cfg, info, baseURL))
	return guardrail.WrapModel(llm, tokenTracker), info.Provider, tokenTracker, nil
}

// checkProviderCredentials rejects a provider that needs an API key and has
// none. Providers that authenticate some other way — a local Ollama, an Azure
// deployment URL, gemini's ADC — are allowed through without a key.
func checkProviderCredentials(info provider.Info, apiKey, baseURL string) error {
	if apiKey == "" && baseURL == "" && !info.Ollama &&
		info.Provider != "gemini" && info.Provider != "ollama" && info.Provider != "azure" {
		return fmt.Errorf("no API key found for provider %q (set %s)", info.Provider, providerEnvVar(info.Provider))
	}
	return nil
}

// resolveOllamaBaseURL settles an Ollama model's endpoint and health-checks a
// local one. Non-Ollama providers keep the base URL they came with.
func resolveOllamaBaseURL(info provider.Info, apiKey, baseURL string) (string, error) {
	if !info.Ollama {
		return baseURL, nil
	}
	baseURL = provider.ResolveOllamaEndpoint(provider.OllamaRouting{
		Model:      info.Model,
		BaseURL:    baseURL,
		APIKey:     apiKey,
		ForceLocal: info.LocalOllama,
	})
	if apiKey == "" && !provider.IsOllamaCloudEndpoint(baseURL) {
		if err := provider.CheckOllama(baseURL); err != nil {
			return "", fmt.Errorf("ollama health check: %w", err)
		}
	}
	return baseURL, nil
}

// resolveSessionProvider resolves the model to a provider, and settles on the
// base URL to reach it at — the runtime flag first, then the configured one.
func resolveSessionProvider(cfg config.Config, flagBaseURL, modelName, providerName string) (provider.Info, string, error) {
	baseURL := flagBaseURL
	if baseURL == "" && providerName != "" {
		baseURL = cfg.ResolveBaseURLs()[providerName]
	}

	info, err := provider.ResolveWithBaseURL(modelName, baseURL)
	if err != nil {
		return provider.Info{}, "", fmt.Errorf("resolving model: %w", err)
	}
	if providerName != "" {
		info.Provider = providerName
		info.Custom = baseURL != ""
	}
	// The role named no provider, so the configured URL could only be found
	// once the model itself resolved one.
	if baseURL == "" {
		baseURL = cfg.ResolveBaseURLs()[info.Provider]
		if baseURL != "" {
			info.Custom = true
		}
	}
	if err := provider.ValidateModel(info); err != nil {
		return provider.Info{}, "", fmt.Errorf("model validation: %w", err)
	}
	return info, baseURL, nil
}

// sessionResources holds what a session's agent is built from, plus the cleanup
// that releases the sandbox, orchestrator, LSP manager and memory behind it.
type sessionResources struct {
	runtime *appinit.Runtime
	proxy   *streamProxy
	bashSup *tools.BashSupervisor
	// approver answers permission "ask" rules through the current turn's peer.
	approver *acpApprover
	// memory arms observation recording once the session id is known.
	memory  *sessionMemory
	cleanup func()
}

// sessionMemory is the observation memory of one ACP session.
type sessionMemory struct {
	store     memory.Store
	worker    *memory.Worker
	recorder  *appinit.MemoryRecorder
	sessionID string
	project   string
}

// arm starts recording under sessionID. A session without memory is a no-op.
func (m *sessionMemory) arm(ctx context.Context, sessionID string) {
	if m == nil || m.store == nil {
		return
	}
	appinit.ArmMemorySession(ctx, m.store, sessionID, m.project, &m.sessionID)
	m.recorder.SetReady(sessionID, m.worker)
}

// buildSessionResources opens the sandbox and starts the subagent orchestrator,
// LSP manager and memory, then hands them to appinit.Build, the same
// composition root the CLI and TUI use. On failure it releases whatever it had
// already opened.
func buildSessionResources(ctx context.Context, rt RuntimeConfig, cfg config.Config, sessions adksession.Service, turn PromptTurn, cwd, providerName string, llm adkmodel.LLM, span trace.Span) (*sessionResources, error) {
	sandboxRoot := cwd
	if rt.SandboxRootFunc != nil {
		sandboxRoot = rt.SandboxRootFunc(turn)
	}

	sandbox, _, err := appinit.NewSandbox(sandboxRoot, os.Getenv("PI_WORKTREE_ROOT"))
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.String("session.sandbox_root", sandbox.Dir()))

	bashSup := tools.NewBashSupervisor()
	orch := newSessionOrchestrator(rt, cfg, cwd)
	lspMgr := lsp.NewManager(&lsp.ManagerConfig{AutoInstall: cfg.LSPAutoInstall()})

	res := &sessionResources{bashSup: bashSup, memory: &sessionMemory{project: cwd}}
	closeMemory := func() {}
	cleanup := func() {
		// Backgrounded commands outlive the turn by design, so the session
		// teardown is the only thing that will ever reap them.
		bashSup.KillAll()
		lspMgr.Shutdown()
		orch.Shutdown()
		closeMemory()
		_ = sandbox.Close()
	}
	res.cleanup = cleanup

	// Memory is best-effort; the summary at close reads the session id the
	// first turn arms. The worker outlives the turn that created it, so it must
	// not inherit that turn's cancellation.
	store, worker, closer := appinit.OpenMemory(context.WithoutCancel(ctx), cfg, false, orch, llm, &res.memory.sessionID, cwd)
	closeMemory = closer
	if store != nil {
		res.memory.store, res.memory.worker = store, worker
		res.memory.recorder = appinit.NewMemoryRecorder(cfg, cwd)
	}

	// The streamProxy is set to the current turn's stream before each RunStreaming
	// call, so tool-call events reach the active ACP peer even though the agent
	// instance is shared across turns.
	proxy := &streamProxy{}
	res.proxy = proxy
	res.approver = &acpApprover{}

	built, err := appinit.Build(appinit.Options{
		Config:         cfg,
		Provider:       providerName,
		Sandbox:        sandbox,
		BashSup:        bashSup,
		Sessions:       sessions,
		Orchestrator:   orch,
		AgentEvent:     func(agentID, eventType, content string) {},
		LSP:            lspMgr,
		LSPMode:        tools.LSPMin,
		MemoryStore:    res.memory.store,
		MemoryRecorder: res.memory.recorder,
		ToolReporter:   proxy,
		Approver:       res.approver,
		Logf:           func(format string, args ...any) { slog.Debug(fmt.Sprintf(format, args...)) },
		Toolsets:       buildToolsetsFromCfg(cfg, rt.KagentTools),
		Warn:           func(format string, args ...any) { slog.Warn(fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	res.runtime = built
	if built.Background != nil {
		// A prompt is request-scoped: there is no channel for a turn that
		// starts after its response, so a finished background run is held and
		// goes in front of the next prompt (runPromptTurn).
		built.Background.HoldResults()
		prev := res.cleanup
		res.cleanup = func() {
			built.Background.Shutdown() // kill children before the sandbox closes
			prev()
		}
	}
	return res, nil
}

// newSessionOrchestrator starts the subagent orchestrator for cwd. Agent
// discovery is best-effort: a failure just means no custom agents.
func newSessionOrchestrator(rt RuntimeConfig, cfg config.Config, cwd string) *subagent.Orchestrator {
	discovery, err := subagent.DiscoverAgents(cwd, subagent.ScopeBoth)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pi-go: warning: agent discovery failed: %v\n", err)
	}
	var agentConfigs []subagent.AgentConfig
	if discovery != nil {
		agentConfigs = discovery.All
	}

	orch := subagent.NewOrchestrator(&cfg, detectGitRoot(cwd), agentConfigs)
	orch.SetProviderOptions(rt.BaseURL, rt.Insecure, rt.Headers)
	return orch
}

// runPromptTurn runs one prompt turn on the cached run session and renders its
// events to the ACP stream. The stop reason follows how the turn ended, so a
// client can tell a finished answer from a spent step allowance or a reply cut
// off at the output limit.
func runPromptTurn(ctx context.Context, turn PromptTurn, ps *piSessionState, stream *adapter.Stream) (PromptResult, error) {
	events, detach := ps.sess.Subscribe()
	defer detach()
	prompt := turn.Prompt
	if ps.background != nil {
		prompt = run.FormatHeldBackground(ps.background.DrainHeld()) + prompt
	}
	if err := ps.sess.Submit(run.Input{Text: prompt}, run.FollowUp); err != nil {
		return PromptResult{}, fmt.Errorf("agent run: %w", err)
	}
	// Canceled mid-turn: stop the input, and if it never started, stop waiting.
	gone := make(chan struct{})
	defer context.AfterFunc(ctx, func() {
		ps.sess.Stop(run.StopUser)
		<-ps.sess.Idle()
		close(gone)
	})()
	// The client went away mid-turn: end the input before returning, or its
	// tools keep running and the rest of its events open the next prompt.
	abandon := func() {
		ps.sess.Stop(run.StopUser)
		<-ps.sess.Idle()
	}
	for {
		var ev run.Event
		select {
		case e, ok := <-events:
			if !ok {
				return PromptResult{FinalText: stream.Final(), StopReason: acp.StopReasonCancelled}, nil
			}
			ev = e
		case <-gone:
			return PromptResult{FinalText: stream.Final(), StopReason: acp.StopReasonCancelled}, nil
		}
		if text, ok := run.NoticeText(ev); ok {
			if err := stream.OnNotice(ctx, text); err != nil {
				abandon()
				return PromptResult{}, fmt.Errorf("stream notice: %w", err)
			}
			continue
		}
		switch ev.Kind {
		case run.KindEvent:
			if err := stream.OnEvent(ctx, ev.Session); err != nil {
				abandon()
				return PromptResult{}, fmt.Errorf("stream event: %w", err)
			}
		case run.KindTurnEnd:
			return turnResult(ev, stream)
		}
	}
}

// turnResult maps how a turn ended to the prompt result. A provider failure or
// a loop the model could not be talked out of is an error, so the client shows
// it rather than an empty answer.
func turnResult(ev run.Event, stream *adapter.Stream) (PromptResult, error) {
	res := PromptResult{FinalText: stream.Final(), StopReason: StopReasonFor(ev.Outcome)}
	if ev.Err != nil {
		return PromptResult{}, fmt.Errorf("agent run: %w", ev.Err)
	}
	return res, nil
}

// StopReasonFor maps a run outcome to the ACP stop reason. The A2A server
// reads the same reason to pick the task state.
func StopReasonFor(o run.Outcome) acp.StopReason {
	switch o {
	case run.OutcomeBudget, run.OutcomeLoop:
		return acp.StopReasonMaxTurnRequests
	case run.OutcomeTruncated:
		return acp.StopReasonMaxTokens
	case run.OutcomeRefused:
		return acp.StopReasonRefusal
	case run.OutcomeStopped:
		return acp.StopReasonCancelled
	}
	return acp.StopReasonEndTurn
}

func providerEnvVar(p string) string {
	switch p {
	case "anthropic":
		return "ANTHROPIC_API_KEY"
	case "openai":
		return "OPENAI_API_KEY"
	case "azure":
		return "AZUREOPENAI_API_KEY"
	case "gemini":
		return "GEMINI_API_KEY"
	default:
		return strings.ToUpper(p) + "_API_KEY"
	}
}

func mergeExtraHeaders(cfgHeaders map[string]string, cliHeaders []string) map[string]string {
	if len(cfgHeaders) == 0 && len(cliHeaders) == 0 {
		return nil
	}
	merged := make(map[string]string)
	for k, v := range cfgHeaders {
		merged[k] = v
	}
	for _, h := range cliHeaders {
		key, val, ok := strings.Cut(h, "=")
		if ok {
			merged[strings.TrimSpace(key)] = strings.TrimSpace(val)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// buildToolsetsFromCfg assembles the toolsets an ACP session exposes: the
// configured MCP servers, the llms.txt documentation sources that back
// fetch_docs, and — when the session is a kagent harness — the kagent control
// plane tools.
//
// The documentation sources belong here for the same reason they do in the
// interactive, one-shot and piagent paths. Without them an ACP session would
// dial an llms.txt entry as MCP, fail on the 405, and never offer the tool
// that can actually read it. A nil return means nothing is configured.
//
// kagent is opt-in rather than env-detected because the two servers that share
// this builder are different callers: `pi a2a` runs as a kagent harness and
// wants the control plane, while `pi acp-server` is an editor's backend and
// has no controller to talk to. Gating on KAGENT_API_URL alone would hand an
// editor session tools that only work inside a cluster.
func buildToolsetsFromCfg(cfg config.Config, kagent bool) []adktool.Toolset {
	toolsets := appinit.BuildToolsets(cfg)
	if kagent {
		// The servers an AgentTemplate declares are compiled by the controller
		// into KAGENT_CONFIG_JSON, never into the Harness spec, so a harness
		// that only reads config files sees none of them. Appending here is
		// what makes "tools: [mcp: ...]" in a template actually reach the
		// model.
		toolsets = append(toolsets, kagentMCPToolsetsFromEnv(os.Getenv)...)
	}
	if kagent {
		// NewKagentToolset returns nil when no controller URL is known, so a
		// harness running outside kagent simply gains nothing.
		if ts := tools.NewKagentToolset(); ts != nil {
			toolsets = append(toolsets, ts)
		}
	}
	return toolsets
}

// detectGitRoot returns the repository root containing dir. Inside a linked
// worktree it resolves the main checkout so the subagent sandbox covers the
// whole repository. See internal/gitroot.
func detectGitRoot(dir string) string {
	return gitroot.Detect(context.Background(), dir)
}
