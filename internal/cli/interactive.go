package cli

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	adkmodel "google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/autocompact"
	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/extension"
	"github.com/dimetron/pi-go/internal/guardrail"
	"github.com/dimetron/pi-go/internal/httplog"
	"github.com/dimetron/pi-go/internal/logger"
	"github.com/dimetron/pi-go/internal/lsp"
	"github.com/dimetron/pi-go/internal/memory"
	"github.com/dimetron/pi-go/internal/notice"
	"github.com/dimetron/pi-go/internal/provider"
	pisession "github.com/dimetron/pi-go/internal/session"
	"github.com/dimetron/pi-go/internal/subagent"
	"github.com/dimetron/pi-go/internal/tools"
	"github.com/dimetron/pi-go/internal/tui"
)

// initResources tracks resources created during deferred init for cleanup.
type initResources struct {
	sandbox    *tools.Sandbox
	lspMgr     *lsp.Manager
	orch       *subagent.Orchestrator
	memStore   memory.Store
	memWorker  *memory.Worker
	sessionLog *logger.Logger
	stdLog     *logger.StdLog // detached before sessionLog closes
	sessionID  string         // captured for resume hint on exit
	bashSup    *tools.BashSupervisor
	// goalTool is the shared goal_complete controller. Held here between the tool
	// set being built and the InitResult handing it to the TUI, which is the only
	// side that knows which cycle is running.
	goalTool *tools.GoalController

	// memSummarizer, with memSessionID and memProject, describes the
	// end-of-session summary written during cleanup. All three are empty when
	// memory is off, which is what makes the closer's summary step a no-op.
	memSummarizer *memory.SessionSummarizer
	memSessionID  string
	memProject    string
}

func (r *initResources) cleanup() {
	// Stop backgrounded shell commands first. Nothing else owns them, so a
	// command still running when the session ends is a leaked process — the
	// exact failure this supervisor was introduced to prevent.
	if r.bashSup != nil {
		r.bashSup.KillAll()
	}
	if r.sessionLog != nil {
		// Detach before closing: a late trace from an in-flight streaming body
		// would otherwise write into a closed file.
		httplog.SetSink(nil)
		r.stdLog.Detach()
		_ = r.sessionLog.Close()
	}
	if r.memWorker != nil {
		ctx, cancel := context.WithTimeout(context.Background(), memoryDrainTimeout)
		drainErr := r.memWorker.Shutdown(ctx)
		cancel()

		// Summarize between the drain and the close, for the reason the piagent
		// closer documents: the drain is what moves the session's queued tool
		// calls into the store, so a summary read before it would describe a
		// prefix of the session and read as complete. The store then has to
		// outlive the summary, because that is where the summary is written.
		if r.memSummarizer != nil {
			summarizeSessionAfterDrain(summarizeParams{
				store:      r.memStore,
				summarizer: r.memSummarizer,
				sessionID:  r.memSessionID,
				project:    r.memProject,
				log:        slog.Default(),
			}, drainErr, true)
		}
	}
	if r.memStore != nil {
		_ = r.memStore.Close()
	}
	if r.lspMgr != nil {
		r.lspMgr.Shutdown()
	}
	if r.orch != nil {
		r.orch.Shutdown()
	}
	if r.sandbox != nil {
		_ = r.sandbox.Close()
	}
}

// runInteractive starts the TUI immediately and performs heavy initialization
// in a background goroutine, reporting progress via InitEvent channel.
func runInteractive(
	ctx context.Context,
	cfg config.Config,
	llm adkmodel.LLM,
	info provider.Info,
	tokenTracker *guardrail.Tracker,
	activeRole, cwd, sandboxRoot, worktreeDir string,
) error {
	initCh := make(chan tui.InitEvent, 32)

	// Dependencies (adk's orphaned-call pruning, for one) write through the
	// standard logger, which defaults to stderr and would paint into the TUI's
	// frame. Redirected first, before the TUI or any init goroutine can log;
	// the session log does not exist yet, so lines are held until deferredInit
	// attaches it.
	stdLog := logger.RedirectStdLog()
	defer stdLog.Restore()

	// Extension notices — a skipped MCP server, a rerouted docs source, an
	// OAuth re-login, a blocked skill — must land in the chat, not on the
	// terminal. The TUI paints its frame with direct cursor control, so a
	// stderr write from a background init goroutine lands inside the layout
	// and stays there until the next full repaint. The send is non-blocking:
	// a notice raised while the TUI is busy is dropped rather than stalling
	// the agent turn behind it. The channel is handed to the TUI below as
	// well as in the InitResult, so it is drained from the first frame and
	// the buffer does not have to hold every startup notice — a run that
	// blocks a large number of skills would otherwise lose the tail.
	noticeCh := make(chan string, 64)
	prevSink := notice.SetSink(func(msg string) {
		select {
		case noticeCh <- msg:
		default:
		}
	})
	defer func() { notice.SetSink(prevSink) }()

	// Started only now that notices are routed to the TUI: an update banner
	// written to os.Stderr would land inside the painted frame.
	go checkForUpdate(ctx, Version)

	// Likewise for anything config load decided: it ran before the sink
	// existed, and the terminal reset before the first frame would have
	// erased a message written then.
	config.NotifyReroutedLLMS(cfg)

	// A user is present and a browser is reachable, so an MCP server that
	// answers 401 can be re-authorized interactively. Headless modes leave
	// this off and skip the server instead of blocking on an approval nobody
	// will see.
	extension.SetInteractiveOAuth(true)
	defer extension.SetInteractiveOAuth(false)

	res := initResources{stdLog: stdLog}
	initDone := make(chan struct{})

	// Create a child context so deferred init is canceled when the TUI exits.
	initCtx, initCancel := context.WithCancel(ctx)

	go func() {
		defer close(initDone)
		defer close(initCh)
		deferredInit(initCtx, cfg, llm, info.Provider, info.Model, info.BaseURL, tokenTracker, cwd, sandboxRoot, worktreeDir, initCh, noticeCh, &res)
	}()

	tuiCfg := tui.Config{
		PlanAutoFix:    planAutoFixEnabled(cfg),
		LLM:            llm,
		AppVersion:     versionString(),
		ModelName:      llm.Name(),
		ProviderName:   info.Provider,
		ThinkingLevel:  cfg.ThinkingLevel,
		ActiveRole:     activeRole,
		Roles:          cfg.Roles,
		WorkDir:        cwd,
		ThemeName:      cfg.Theme,
		TokenTracker:   tokenTracker,
		LifecycleHooks: convertHooks(cfg.Hooks),
		DeferredInit:   initCh,
		SystemNoticeCh: noticeCh,
		A2A:            cfg.A2A,
	}
	applyModelSwitching(&tuiCfg, cfg, tokenTracker)
	tuiErr := tui.Run(ctx, tuiCfg)

	initCancel() // signal deferred init to stop
	<-initDone

	// Print session ID and resume command on exit.
	if res.sessionID != "" {
		fmt.Fprintf(os.Stderr, "\nSession: %s\nResume:  pi --session %s\n", res.sessionID, res.sessionID)
	}

	res.cleanup()
	return tuiErr
}

// deferredInit performs all heavy initialization, sending progress via ch.
// Resources that need cleanup are stored in res.
func deferredInit(
	ctx context.Context,
	cfg config.Config,
	llm adkmodel.LLM,
	providerName string,
	modelName string,
	baseURL string,
	tokenTracker *guardrail.Tracker,
	cwd, sandboxRoot, worktreeDir string,
	ch chan<- tui.InitEvent,
	noticeCh chan string,
	res *initResources,
) {
	initTotal := deferredInitTotal(cfg)
	send := func(item string, done bool) {
		ch <- tui.InitEvent{Item: item, Done: done, Total: initTotal}
	}
	fail := func(err error) {
		ch <- tui.InitEvent{Err: err}
	}

	// --- Phase 1: Core tools (fast, needed by everything) ---
	send("tools", false)

	coreTools, err := deferredInitCoreTools(sandboxRoot, worktreeDir, res)
	if err != nil {
		fail(err)
		return
	}
	sandbox, bashSup := res.sandbox, res.bashSup

	send("tools", true)

	// --- Phase 2: Parallel subsystems ---
	ps := runDeferredInitPhase2(ctx, cfg, cwd, send)

	// --- Phase 3: Sequential finalization ---
	send("agent", false)

	// Store cleanup resources.
	res.lspMgr = ps.lspMgr

	// Build orchestrator (needs git results).
	orch := subagent.NewOrchestrator(&cfg, ps.repoRoot, ps.agentConfigs)
	orch.SetProviderOptions(flagURL, flagInsecure, flagHeaders)
	res.orch = orch

	// Build agent event channel and tools.
	agentEventCh := make(chan tui.AgentSubEvent, 128)
	agentEventCB := func(agentID, eventType, content string) {
		select {
		case agentEventCh <- tui.AgentSubEvent{AgentID: agentID, Kind: eventType, Content: content}:
		default:
		}
	}
	agentTools, _ := tools.AgentTools(orch, agentEventCB)
	coreTools = append(coreTools, agentTools...)

	// Stream live shell output to the same channel the subagent cards use. The
	// prefix keeps the two streams apart; the non-blocking send in agentEventCB
	// is what keeps a slow UI from stalling a running command.
	bashSup.SetSink(func(execID, kind, content string) {
		agentEventCB(execID, tui.BashEventKind(kind), content)
	})

	// Append LSP tools.
	if ps.lspAvailable {
		lt, _ := tools.LSPToolsFor(ps.lspMgr, sandbox, resolveLSPMode())
		coreTools = append(coreTools, lt...)
	}

	coreTools, memStore, memRecorder := appendDeferredMemoryTools(cfg, cwd, coreTools)

	// Build system instruction. The parts are kept so the context gauge can
	// attribute overhead to each section; composing them here is what keeps the
	// breakdown honest — instruction is literally parts.String().
	instructionParts := buildDeferredInstructionParts()
	instruction := instructionParts.String()

	cbs := buildDeferredCallbacks(cfg, providerName, sandbox, ps.lspMgr, memRecorder)

	// Session service.
	sessionsPath, sessionSvc, err := openSessionService()
	if err != nil {
		fail(err)
		return
	}

	mcpToolsets := ps.mcpToolsets
	// llms.txt documentation sources are cheap to build (no network), so they
	// attach synchronously here rather than through the deferred loader that
	// handles MCP servers. Without this the fetch_docs tool exists in one-shot
	// and piagent modes but never in the interactive TUI. It goes into
	// coreTools rather than mcpToolsets: the context gauge's toolsetBytes only
	// counts *extension.resilientToolset entries, so a local toolset there
	// would be live for the model yet invisible in the breakdown, and the MCP
	// panel would list a non-MCP source.
	if llms := cfg.LLMSSources(); llms != nil {
		coreTools = append(coreTools, tools.LLMSTools(tools.NewLLMSCachedToolset(llms))...)
	}
	// Gemini search grounding (see agent.GeminiGroundingTool doc).
	//
	// APPEND — never replace. Assigning coreTools = []adktool.Tool{gTool} here
	// leaves the agent with *no* tools at all: bash, read, write, edit, grep,
	// ls, subagent, LSP and memory all vanish, and the model, given no function
	// declarations, invents names like "execute_command" and gets back
	// "tool not found. Available tools: " with an empty list.
	//
	// The built-in search coexists with function declarations: geminitool's
	// ProcessRequest appends to req.Config.Tools rather than overwriting it, and
	// a single Gemini turn will happily call `read` and `google_search` both.
	if gTool, ok := agent.GeminiGroundingTool(providerName, modelName); ok {
		coreTools = append(coreTools, gTool)
	}

	// A small-window model gets the compact start (see compactContextWindow).
	// The parts are replaced along with the tools so the context gauge keeps
	// measuring what is actually sent.
	if useCompactProfile(providerName, modelName) {
		coreTools, mcpToolsets = essentialTools(coreTools), nil
		instructionParts = compactInstructionParts()
		instruction = instructionParts.String()
	}

	// Session logger. Created before the agent so it can capture the agent's
	// non-fatal diagnostics (e.g. unresolved instruction placeholders) in the
	// session log instead of leaking them to stderr and corrupting the TUI.
	// SessionStart is deferred until the session ID is resolved below.
	sessionLog, logErr := logger.New()
	if logErr == nil {
		res.sessionLog = sessionLog
		res.stdLog.Attach(sessionLog)
		// --trace-http entries are dropped until the log file exists; the
		// transport is built before this point. See the matching note in
		// cli.go. Detached on shutdown where sessionLog is closed.
		httplog.SetSink(logger.HTTPSink(sessionLog))
	}

	// Create agent.
	ag, err := agent.New(agent.Config{
		Model:                llm,
		Tools:                coreTools,
		Toolsets:             mcpToolsets,
		Instruction:          instruction,
		SessionService:       sessionSvc,
		Version:              versionString(),
		BeforeToolCallbacks:  cbs.beforeTool,
		AfterToolCallbacks:   cbs.afterTool,
		BeforeModelCallbacks: cbs.beforeModel,
		AfterModelCallbacks:  cbs.afterModel,
		Logger:               sessionLog,
	})
	if err != nil {
		fail(fmt.Errorf("creating agent: %w", err))
		return
	}

	sessionID, defaultTitle, resumed, err := resolveDeferredSession(ctx, ag, sessionSvc, llm, providerName, baseURL)
	if err != nil {
		fail(err)
		return
	}

	// Store session ID for resume hint on exit.
	res.sessionID = sessionID

	// Two-stage auto-compaction, installed as a pre-turn hook so history is
	// only ever rewritten between turns. It shares the caller's notice channel
	// — a buffered, non-blocking send, so a compaction notice never blocks the
	// turn if the TUI is momentarily busy.
	if hook := autocompact.BuildHook(autocompact.Deps{
		SessionSvc:    sessionSvc,
		Tracker:       tokenTracker,
		Deduper:       cbs.deduper,
		Cfg:           autocompact.ConfigFrom(cfg),
		Log:           sessionLog,
		SummarizerLLM: llm,
		Notify: func(msg string) {
			select {
			case noticeCh <- msg:
			default:
			}
		},
	}); hook != nil {
		ag.SetPreTurnHook(hook)
	}

	// Capture ACP subagent events (claude, gemini) under the session dir.
	res.orch.SetACPLogPath(filepath.Join(sessionsPath, sessionID, "acp.jsonl"))

	// Session logger was created above; record the session start now that the
	// session ID is known.
	if logErr == nil {
		sessionLog.SessionStart(sessionID, llm.Name(), providerName, provider.BackendName(provider.Info{Provider: providerName}, config.APIKeys()[providerName], baseURL), baseURL, "interactive")
	}

	// Commit message function.
	commitMsgFn := buildCommitMsgFunc(ctx, cfg)

	send("agent", true)

	// Send final result.
	ch <- tui.InitEvent{
		Done: true,
		Result: &tui.InitResult{
			Agent:             ag,
			SessionID:         sessionID,
			SessionTitle:      defaultTitle,
			Resumed:           resumed,
			SessionService:    sessionSvc,
			Orchestrator:      orch,
			Logger:            sessionLog,
			Skills:            ps.skills,
			SkillDirs:         ps.skillDirs,
			GenerateCommitMsg: commitMsgFn,
			AgentEventCh:      agentEventCh,
			SystemNoticeCh:    noticeCh,
			ContextBreakdown: buildContextBreakdown(
				instructionParts, coreTools, mcpToolsets, ps.skills, ps.agentConfigs),
			TokenTracker:    tokenTracker,
			CompactMetrics:  cbs.compactMetrics,
			GitBranch:       ps.gitBranch,
			DiffAdded:       ps.diffAdded,
			DiffRemoved:     ps.diffRemoved,
			GoalTool:        res.goalTool,
			BaseInstruction: instruction,
			MCPToolsets:     ps.mcpToolsets,
			MCPServers:      buildMCPServerConfigs(cfg),
		},
	}

	if memStore != nil {
		initMemoryAfterUI(ctx, cfg, cwd, sessionID, orch, llm, memStore, memRecorder, res)
	}
}

// deferredInitCoreTools builds the sandbox, the bash supervisor and the core
// tool set. Both the sandbox and the supervisor are recorded on res as soon as
// they exist, so a later failure here still leaves them for cleanup to close.
func deferredInitCoreTools(sandboxRoot, worktreeDir string, res *initResources) ([]adktool.Tool, error) {
	sandbox, err := tools.NewSandbox(sandboxRoot, worktreeDir)
	if err != nil {
		return nil, fmt.Errorf("creating sandbox: %w", err)
	}
	res.sandbox = sandbox

	// Allow agent tools to access ~/.pi-go/ (logs, sessions, config).
	if home, hErr := os.UserHomeDir(); hErr == nil {
		_ = sandbox.AddExtraDir(filepath.Join(home, ".pi-go"), tools.WithProtected(tools.PiHomeProtected()...))
	}

	// The supervisor is built here, before the UI event channel exists, because
	// the bash tool needs it at construction time. Its sink is attached later,
	// once there is somewhere to stream to.
	bashSup := tools.NewBashSupervisor()
	res.bashSup = bashSup

	goalOpt, goalTool := tools.WithGoal()
	res.goalTool = goalTool
	coreTools, err := tools.CoreTools(sandbox, append(coreToolOptions(bashSup), goalOpt)...)
	if err != nil {
		return nil, fmt.Errorf("creating core tools: %w", err)
	}
	bashCtlTools, err := tools.BashControlTools(bashSup)
	if err != nil {
		return nil, fmt.Errorf("creating bash control tools: %w", err)
	}
	return append(coreTools, bashCtlTools...), nil
}

// deferredParallelState collects what the phase-2 goroutines discover. Fields
// written by more than one goroutine are guarded by mu.
type deferredParallelState struct {
	mu sync.Mutex

	// Git + subagents
	repoRoot     string
	agentConfigs []subagent.AgentConfig
	gitBranch    string
	diffAdded    int
	diffRemoved  int

	// LSP
	lspMgr *lsp.Manager
	// lspAvailable gates the LSP tools; they are built later, once the sandbox
	// that confines the files they may name exists.
	lspAvailable bool

	// MCP
	mcpToolsets []adktool.Toolset

	// Skills
	skills    []extension.Skill
	skillDirs []string
}

// runDeferredInitPhase2 discovers git state, LSP servers, MCP toolsets and
// skills concurrently and returns once all four are done.
func runDeferredInitPhase2(ctx context.Context, cfg config.Config, cwd string, send func(item string, done bool)) *deferredParallelState {
	var ps deferredParallelState
	var wg sync.WaitGroup

	// Git + subagent discovery
	wg.Add(1)
	go func() {
		defer wg.Done()
		send("git", false)
		ps.repoRoot = detectGitRoot(ctx, cwd)
		discovery, _ := subagent.DiscoverAgents(cwd, subagent.ScopeBoth)
		if discovery != nil {
			ps.agentConfigs = discovery.All
		}
		ps.gitBranch = detectBranch(ctx, cwd)
		ps.diffAdded, ps.diffRemoved = computeDiffStats(ctx, cwd)
		send("git", true)
	}()

	// LSP
	wg.Add(1)
	go func() {
		defer wg.Done()
		send("lsp", false)
		mgr := lsp.NewManager(nil)
		// Only advertise the LSP tools when a server can actually answer them —
		// see the matching note in cli.go. The manager itself is always kept:
		// the after-tool callback and diagnostics plumbing cost nothing idle.
		avail := mgr.AnyAvailable()
		ps.mu.Lock()
		ps.lspMgr = mgr
		ps.lspAvailable = avail
		ps.mu.Unlock()
		send("lsp", true)
	}()

	// MCP
	wg.Add(1)
	go func() {
		defer wg.Done()
		if cfg.MCP == nil || len(cfg.MCP.Servers) == 0 {
			return
		}
		send("mcp", false)
		ts, _ := extension.BuildMCPToolsets(buildMCPServerConfigs(cfg))
		ps.mu.Lock()
		ps.mcpToolsets = ts
		ps.mu.Unlock()
		send("mcp", true)
	}()

	// Skills
	wg.Add(1)
	go func() {
		defer wg.Done()
		send("skills", false)
		dirs := extension.DefaultSkillDirs()
		sk, _ := extension.LoadSkills(dirs...)
		ps.mu.Lock()
		ps.skills = sk
		ps.skillDirs = dirs
		ps.mu.Unlock()
		send("skills", true)
	}()

	wg.Wait()
	return &ps
}

// appendDeferredMemoryTools adds the memory tools when memory is enabled and
// returns the lazy store and observation recorder they run against. Both are
// nil when memory is off, which is what gates the post-UI memory init.
func appendDeferredMemoryTools(cfg config.Config, cwd string, coreTools []adktool.Tool) ([]adktool.Tool, *lazyMemoryStore, *deferredMemoryRecorder) {
	if !deferredMemoryEnabled(cfg) {
		return coreTools, nil, nil
	}
	memStore := newLazyMemoryStore()
	if memTools, memErr := tools.MemoryTools(memStore); memErr == nil {
		coreTools = append(coreTools, memTools...)
	}
	return coreTools, memStore, newDeferredMemoryRecorder(cfg, cwd)
}

// buildDeferredInstructionParts returns the system instruction as its parts:
// --system replaces the base outright, otherwise the built-in set is loaded.
func buildDeferredInstructionParts() agent.InstructionParts {
	if flagSystem != "" {
		return agent.InstructionParts{Base: flagSystem}
	}
	return agent.LoadInstructionParts(agent.SystemInstruction)
}

// deferredCallbacks is the callback wiring for the interactive agent, plus the
// two objects the caller still needs a handle on: the deduper the auto-compact
// hook shares, and the metrics the context gauge reads.
type deferredCallbacks struct {
	beforeTool     []llmagent.BeforeToolCallback
	afterTool      []llmagent.AfterToolCallback
	beforeModel    []llmagent.BeforeModelCallback
	afterModel     []llmagent.AfterModelCallback
	deduper        *tools.ResultDeduper
	compactMetrics *tools.CompactMetrics
}

// buildDeferredCallbacks assembles the tool and model callback chains in the
// order they must run.
func buildDeferredCallbacks(
	cfg config.Config,
	providerName string,
	sandbox *tools.Sandbox,
	lspMgr *lsp.Manager,
	memRecorder *deferredMemoryRecorder,
) deferredCallbacks {
	compactorCfg := compactorConfigFrom(cfg)
	compactMetrics := tools.NewCompactMetrics()
	compactorCB := tools.BuildCompactorCallback(compactorCfg, compactMetrics)
	resultDeduper := tools.NewResultDeduper()

	hooks := convertHooks(cfg.Hooks)
	beforeCBs := extension.BuildBeforeToolCallbacks(hooks)
	afterCBs := extension.BuildAfterToolCallbacks(hooks)

	// Always add OTEL tracing callbacks so all tool calls are traced.
	tracingBefore, tracingAfter := extension.BuildTracingCallbacks()
	beforeCBs = append(beforeCBs, tracingBefore...)
	afterCBs = append(afterCBs, tracingAfter...)
	if lspMgr != nil {
		afterCBs = append(afterCBs, lsp.BuildLSPAfterToolCallback(lspMgr))
	}
	// Dedup runs BEFORE the compactor: its hash must cover the bytes the tool
	// produced, not the truncated form. Compaction is lossy, so hashing after it
	// makes two different results collide and the second is wrongly reported as
	// "content is unchanged". See the note in cli.go where the same chain is
	// wired for non-interactive runs.
	afterCBs = append(afterCBs, tools.BuildDedupCallback(resultDeduper), compactorCB)

	// LLM tracing: before/after model callbacks emit spans per LLM invocation.
	llmBefore, llmAfter := extension.BuildLLMTracingCallbacks(providerName)

	// Inject image bytes (screenshots) as visible InlineData parts for the model.
	llmBefore = append(llmBefore, extension.BuildReadImageCallback(sandbox, providerName))

	if memRecorder != nil {
		afterCBs = append(afterCBs, memRecorder.afterTool)
	}

	// Fold the after-tool chain into the single callback ADK runs. ADK's
	// Flow.invokeAfterToolCallbacks returns at the first callback that yields a
	// non-nil result, and every callback above returns the result map, so
	// passing the slice would run only the first and skip the rest — which is
	// how dedup, the compactor and memory recording were all dead in production.
	return deferredCallbacks{
		beforeTool:     beforeCBs,
		afterTool:      extension.ComposeAfterToolChain(afterCBs),
		beforeModel:    llmBefore,
		afterModel:     llmAfter,
		deduper:        resultDeduper,
		compactMetrics: compactMetrics,
	}
}

// resolveDeferredSession returns the session to run in — the one named by
// --continue/--session if there is one, otherwise a fresh one — and records the
// model and backend it is running under.
func resolveDeferredSession(
	ctx context.Context,
	ag *agent.Agent,
	sessionSvc *pisession.FileService,
	llm adkmodel.LLM,
	providerName, baseURL string,
) (sessionID, defaultTitle string, resumed bool, err error) {
	// --continue is resolved in the fast path, which sets flagSession.
	sessionID = flagSession
	resumed = sessionID != ""
	if sessionID == "" {
		sessionID, defaultTitle, err = ag.CreateSession(ctx)
		if err != nil {
			return "", "", false, fmt.Errorf("creating session: %w", err)
		}
	}

	// Keep the recorded model honest. meta.Model used to be written once, at
	// creation, so a session resumed under a different model (via --model) kept
	// advertising the old one — and the next resume would restore that instead
	// of what the session actually last ran with.
	if resumed {
		_ = sessionSvc.SetSessionModel(sessionID, llm.Name()) // best-effort metadata
	}
	// Record the backend for every session, resumed or fresh. The model name on
	// its own does not identify what actually served the request, which is the
	// first thing anyone needs when reading a transcript back.
	_ = sessionSvc.SetSessionProvider(sessionID, providerName, baseURL) // best-effort metadata

	return sessionID, defaultTitle, resumed, nil
}

type lazyMemoryStore struct {
	mu    sync.RWMutex
	ready chan struct{}
	store memory.Store
	err   error
}

func newLazyMemoryStore() *lazyMemoryStore {
	return &lazyMemoryStore{ready: make(chan struct{})}
}

func (s *lazyMemoryStore) setReady(store memory.Store, err error) {
	s.mu.Lock()
	s.store = store
	s.err = err
	s.mu.Unlock()
	close(s.ready)
}

func (s *lazyMemoryStore) wait(ctx context.Context) (memory.Store, error) {
	select {
	case <-s.ready:
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.err != nil {
			return nil, s.err
		}
		if s.store == nil {
			return nil, fmt.Errorf("memory store unavailable")
		}
		return s.store, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *lazyMemoryStore) CreateSession(ctx context.Context, sess *memory.Session) error {
	store, err := s.wait(ctx)
	if err != nil {
		return err
	}
	return store.CreateSession(ctx, sess)
}

func (s *lazyMemoryStore) CompleteSession(ctx context.Context, sessionID string) error {
	store, err := s.wait(ctx)
	if err != nil {
		return err
	}
	return store.CompleteSession(ctx, sessionID)
}

func (s *lazyMemoryStore) InsertObservation(ctx context.Context, obs *memory.Observation) error {
	store, err := s.wait(ctx)
	if err != nil {
		return err
	}
	return store.InsertObservation(ctx, obs)
}

func (s *lazyMemoryStore) GetObservations(ctx context.Context, ids []int64) ([]*memory.Observation, error) {
	store, err := s.wait(ctx)
	if err != nil {
		return nil, err
	}
	return store.GetObservations(ctx, ids)
}

func (s *lazyMemoryStore) RecentObservations(ctx context.Context, project string, limit int) ([]*memory.Observation, error) {
	store, err := s.wait(ctx)
	if err != nil {
		return nil, err
	}
	return store.RecentObservations(ctx, project, limit)
}

func (s *lazyMemoryStore) SessionObservations(ctx context.Context, sessionID string) ([]*memory.Observation, error) {
	store, err := s.wait(ctx)
	if err != nil {
		return nil, err
	}
	return store.SessionObservations(ctx, sessionID)
}

func (s *lazyMemoryStore) UpsertSummary(ctx context.Context, sum *memory.SessionSummary) error {
	store, err := s.wait(ctx)
	if err != nil {
		return err
	}
	return store.UpsertSummary(ctx, sum)
}

func (s *lazyMemoryStore) RecentSummaries(ctx context.Context, project string, limit int) ([]*memory.SessionSummary, error) {
	store, err := s.wait(ctx)
	if err != nil {
		return nil, err
	}
	return store.RecentSummaries(ctx, project, limit)
}

func (s *lazyMemoryStore) Search(ctx context.Context, q memory.SearchQuery) (*memory.SearchResult, error) {
	store, err := s.wait(ctx)
	if err != nil {
		return nil, err
	}
	return store.Search(ctx, q)
}

func (s *lazyMemoryStore) Timeline(ctx context.Context, anchorID int64, before, after int) ([]*memory.Observation, error) {
	store, err := s.wait(ctx)
	if err != nil {
		return nil, err
	}
	return store.Timeline(ctx, anchorID, before, after)
}

func (s *lazyMemoryStore) Close() error {
	return nil
}

type deferredMemoryRecorder struct {
	mu            sync.RWMutex
	project       string
	excludedTools map[string]bool
	sessionID     string
	worker        *memory.Worker
}

func newDeferredMemoryRecorder(cfg config.Config, project string) *deferredMemoryRecorder {
	excluded := make(map[string]bool)
	if cfg.Memory != nil {
		for _, name := range cfg.Memory.ExcludedTools {
			excluded[name] = true
		}
	}
	return &deferredMemoryRecorder{
		project:       project,
		excludedTools: excluded,
	}
}

func (r *deferredMemoryRecorder) setReady(sessionID string, worker *memory.Worker) {
	r.mu.Lock()
	r.sessionID = sessionID
	r.worker = worker
	r.mu.Unlock()
}

func (r *deferredMemoryRecorder) afterTool(_ adkagent.Context, t adktool.Tool, args, result map[string]any, toolErr error) (map[string]any, error) {
	if toolErr != nil {
		return result, nil
	}

	name := t.Name()
	r.mu.RLock()
	worker := r.worker
	sessionID := r.sessionID
	excluded := r.excludedTools[name]
	project := r.project
	r.mu.RUnlock()

	if worker == nil || sessionID == "" || excluded {
		return result, nil
	}

	worker.Enqueue(memory.RawObservation{
		SessionID:  sessionID,
		Project:    project,
		ToolName:   name,
		ToolInput:  args,
		ToolOutput: result,
		Timestamp:  time.Now(),
	})
	return result, nil
}

func initMemoryAfterUI(
	ctx context.Context,
	cfg config.Config,
	cwd string,
	sessionID string,
	orch *subagent.Orchestrator,
	llm adkmodel.LLM,
	store *lazyMemoryStore,
	recorder *deferredMemoryRecorder,
	res *initResources,
) {
	memCfg := deferredMemoryConfig(cfg)
	dbPath := deferredMemoryDBPath(memCfg)
	if dbPath == "" {
		store.setReady(nil, fmt.Errorf("memory init: home directory unavailable"))
		return
	}

	memDB, err := memory.OpenDB(dbPath)
	if err != nil {
		store.setReady(nil, fmt.Errorf("memory init: %w", err))
		return
	}

	memStore := memory.NewSQLiteStore(memDB)
	_ = memStore.CreateSession(ctx, &memory.Session{
		SessionID: sessionID,
		Project:   cwd,
		StartedAt: time.Now(),
		Status:    "active",
	})

	compressorName, known := cfg.ResolveCompressor()
	if !known {
		slog.Warn("memory: unknown compressor in config, using default",
			"configured", cfg.Memory.Compressor, "using", compressorName)
	}

	worker := memory.NewWorker(memStore, memory.NewCompressor(compressorName, orch), memCfg.MaxPending)
	worker.Start(ctx)

	// The summary is written by initResources.cleanup after the worker has
	// drained, so it is held here rather than run now: at this point no tool
	// call has been made, and a summary written here would describe an empty
	// session.
	res.memSessionID = sessionID
	res.memProject = cwd
	res.memSummarizer = memory.NewSessionSummarizer(memStore, llm)

	res.memStore = memStore
	res.memWorker = worker
	if recorder != nil {
		recorder.setReady(sessionID, worker)
	}
	store.setReady(memStore, nil)
}

func deferredMemoryConfig(cfg config.Config) config.MemoryConfig {
	memCfg := config.MemoryDefaults()
	if cfg.Memory == nil {
		return memCfg
	}
	if cfg.Memory.DBPath != "" {
		memCfg.DBPath = cfg.Memory.DBPath
	}
	if cfg.Memory.TokenBudget > 0 {
		memCfg.TokenBudget = cfg.Memory.TokenBudget
	}
	if cfg.Memory.MaxPending > 0 {
		memCfg.MaxPending = cfg.Memory.MaxPending
	}
	if cfg.Memory.LookbackHours > 0 {
		memCfg.LookbackHours = cfg.Memory.LookbackHours //nolint:govet // reserved for future use
	}
	return memCfg
}

func deferredMemoryDBPath(memCfg config.MemoryConfig) string {
	if memCfg.DBPath != "" {
		return memCfg.DBPath
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".pi-go", "memory", "claude-mem.db")
}

func deferredInitTotal(cfg config.Config) int {
	total := 5 // tools, git, lsp, skills, agent
	if cfg.MCP != nil && len(cfg.MCP.Servers) > 0 {
		total++
	}
	if deferredMemoryEnabled(cfg) {
		total++
	}
	return total
}

func deferredMemoryEnabled(cfg config.Config) bool {
	if flagMemoryOff {
		return false
	}
	return cfg.Memory == nil || cfg.Memory.Enabled == nil || *cfg.Memory.Enabled
}

// detectBranch returns the current git branch name.
func detectBranch(ctx context.Context, workDir string) string {
	ctx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--abbrev-ref", "HEAD")
	if workDir != "" {
		cmd.Dir = workDir
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// computeDiffStats returns added and removed line counts from git diff,
// including lines from untracked files.
func computeDiffStats(ctx context.Context, cwd string) (added, removed int) {
	diffCtx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(diffCtx, "git", "diff", "--numstat", "HEAD")
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var a, r int
		if _, err := fmt.Sscanf(line, "%d\t%d\t", &a, &r); err == nil {
			added += a
			removed += r
		}
	}
	added += countUntrackedLines(ctx, cwd)
	return added, removed
}

// countUntrackedLines counts total lines across untracked files. The whole
// operation (ls-files plus one wc per file) shares a single bounded timeout
// so a large or stalled untracked-file set can't hang the init pipeline.
func countUntrackedLines(ctx context.Context, cwd string) int {
	ctx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "ls-files", "--others", "--exclude-standard")
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	total := 0
	for _, file := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if file == "" {
			continue
		}
		wc := exec.CommandContext(ctx, "wc", "-l", file)
		wc.Dir = cwd
		wcOut, err := wc.Output()
		if err != nil {
			continue
		}
		var lines int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(wcOut)), "%d", &lines); err == nil {
			total += lines
		}
	}
	return total
}

// buildMCPServerConfigs converts config.MCPServer slice to extension.MCPServerConfig slice.
func buildMCPServerConfigs(cfg config.Config) []extension.MCPServerConfig {
	if cfg.MCP == nil {
		return nil
	}
	out := make([]extension.MCPServerConfig, len(cfg.MCP.Servers))
	for i, s := range cfg.MCP.Servers {
		out[i] = extension.MCPServerConfig{
			Name:    s.Name,
			Command: s.Command,
			Args:    s.Args,
			URL:     s.URL,
			Headers: s.Headers,
			OAuth:   s.OAuth,
		}
	}
	return out
}

// buildSwitchedLLM creates a new LLM instance for the given model name using
// the current config and token tracker. It resolves the provider, validates
// the model, creates the LLM, updates the token tracker's context window size,
// and wraps it with the guardrail. Used by the TUI /model <name> command.
func buildSwitchedLLM(ctx context.Context, cfg config.Config, tokenTracker *guardrail.Tracker, modelName string) (adkmodel.LLM, string, string, error) {
	providerName := ""
	if rc, ok := cfg.Roles["default"]; ok && rc.Provider != "" {
		providerName = rc.Provider
	}

	info, baseURL, apiKey, err := resolveSwitchedModel(cfg, modelName, providerName)
	if err != nil {
		return nil, "", "", err
	}

	llmOpts := &provider.LLMOptions{
		ExtraHeaders: mergeExtraHeaders(cfg.ExtraHeaders, flagHeaders),
	}
	applyTransportOptions(llmOpts, cfg, info)
	llm, err := provider.NewLLM(ctx, info, apiKey, baseURL, cfg.ThinkingLevel, llmOpts)
	if err != nil {
		return nil, "", "", fmt.Errorf("creating LLM: %w", err)
	}

	tokenTracker.SetContextWindowSize(switchContextWindowSize(ctx, cfg, info, baseURL))
	llm = guardrail.WrapModel(llm, tokenTracker)

	return llm, switchedModelName(info), info.Provider, nil
}

// applyModelSwitching wires the TUI's /model hooks to this process's config
// and token tracker: switching by name, switching on a named provider, listing
// a provider's models, and the providers worth listing.
func applyModelSwitching(tc *tui.Config, cfg config.Config, tokenTracker *guardrail.Tracker) {
	tc.ModelSwitcher = func(ctx context.Context, modelName string) (adkmodel.LLM, string, string, error) {
		return buildSwitchedLLM(ctx, cfg, tokenTracker, modelName)
	}
	tc.ProviderModelSwitcher = func(ctx context.Context, modelName, providerName string) (adkmodel.LLM, string, string, error) {
		return buildSwitchedLLMForProvider(ctx, cfg, tokenTracker, routedModelName(modelName, providerName), providerName)
	}
	tc.ModelLister = func(ctx context.Context, providerName string) ([]provider.ModelInfo, error) {
		return listProviderModels(ctx, cfg, providerName)
	}
	tc.ModelProviders = func() []string {
		return configuredListProviders(config.APIKeys(), cfg.ResolveBaseURLs())
	}
}

// buildSwitchedLLMForProvider is buildSwitchedLLM with the provider named by
// the caller instead of pinned by the default role.
//
// buildSwitchedLLM seeds the provider from the default role and then overrides
// detection with it, so a stale pin would route e.g. an OpenAI model through
// Ollama. Substitute the provider the caller named; when it names none,
// clearing the pin lets pi-go detect from the model name.
func buildSwitchedLLMForProvider(ctx context.Context, cfg config.Config, tokenTracker *guardrail.Tracker, modelName, providerName string) (adkmodel.LLM, string, string, error) {
	switchCfg := cfg
	switchCfg.Roles = maps.Clone(cfg.Roles)
	if switchCfg.Roles == nil {
		switchCfg.Roles = map[string]config.RoleConfig{}
	}
	rc := switchCfg.Roles["default"]
	rc.Provider = providerName
	switchCfg.Roles["default"] = rc
	return buildSwitchedLLM(ctx, switchCfg, tokenTracker, modelName)
}

// routedModelPrefixes are the providers whose "<provider>/" prefix model
// resolution strips exactly once. A listed ID is the provider's own name for
// the model and must arrive with every segment: agentgateway and openrouter
// serve IDs such as "openai/gpt-5" and "openrouter/auto", which resolution
// would otherwise read as native OpenAI or cut to "auto".
//
// Ollama is left out on purpose: "ollama/" also asserts a local daemon, which
// would pull an Ollama Cloud model off api.ollama.com.
var routedModelPrefixes = []string{"agentgateway", "openrouter", "opencode", "openai", "azure", "mistral", "anthropic", "fm"}

// routedModelName prefixes a listed model ID with "<providerName>/" so the
// one strip resolution performs leaves the ID verbatim. It is for IDs taken
// from that provider's own listing, which never carry the routing prefix; a
// name typed by a user or sent by an RPC client goes through unchanged paths.
func routedModelName(modelName, providerName string) string {
	if !slices.Contains(routedModelPrefixes, providerName) {
		return modelName
	}
	return providerName + "/" + modelName
}

// listProviderModels lists the models one provider serves, for the TUI's
// /model switch picker: the same query, endpoint resolution and filtering as
// `pi model list <provider>`, sorted newest first.
func listProviderModels(ctx context.Context, cfg config.Config, providerName string) ([]provider.ModelInfo, error) {
	opts := provider.ListModelsOptions{
		APIKey:   config.APIKeys()[providerName],
		Insecure: flagInsecure,
		BaseURL:  modelListBaseURL(providerName, cfg.ResolveBaseURLs()),
	}
	models, err := provider.ListModels(ctx, providerName, opts)
	if err != nil {
		return nil, err
	}
	models = enrichAndFilterModels(providerName, models)
	sortModelsNewestFirst(models)
	return models, nil
}

// resolveSwitchedModel resolves modelName to a validated model info plus the
// endpoint and API key to reach it: provider auto-detection from config's
// default role, base URL resolution, model validation, and Ollama endpoint
// fallback all happen here.
func resolveSwitchedModel(cfg config.Config, modelName, providerName string) (provider.Info, string, string, error) {
	baseURL := flagURL
	if baseURL == "" && providerName != "" {
		baseURLs := cfg.ResolveBaseURLs()
		baseURL = baseURLs[providerName]
	}

	info, err := provider.ResolveWithBaseURL(modelName, baseURL)
	if err != nil {
		if providerName == "" {
			return provider.Info{}, "", "", fmt.Errorf("resolving model: %w", err)
		}
		// The provider is named, so detecting it from the model name is not
		// needed; a name detection does not know (gemma-4-31b-it on Gemini,
		// llama3 on Ollama) is still the provider's to accept or reject, which
		// ValidateModel checks against its catalog below.
		info = provider.Info{Provider: providerName, Model: modelName, Ollama: providerName == "ollama"}
	}
	if providerName != "" {
		info.Provider = providerName
		info.Custom = baseURL != ""
	}
	if baseURL == "" {
		baseURLs := cfg.ResolveBaseURLs()
		baseURL = baseURLs[info.Provider]
		if baseURL != "" {
			info.Custom = true
		}
	}
	if err := provider.ValidateModel(info); err != nil {
		return provider.Info{}, "", "", fmt.Errorf("model validation: %w", err)
	}

	apiKey := config.APIKeys()[info.Provider]

	if info.Ollama {
		baseURL = provider.ResolveOllamaEndpoint(provider.OllamaRouting{
			Model:      info.Model,
			BaseURL:    baseURL,
			APIKey:     apiKey,
			ForceLocal: info.LocalOllama,
		})
	}

	// Record the endpoint actually chosen, after every fallback above has had
	// its say, so session metadata names the backend rather than leaving the
	// model name to be interpreted.
	info.BaseURL = baseURL
	return info, baseURL, apiKey, nil
}

// switchContextWindowSize determines the context window for the switched
// model: embedded catalog first, then live queries for Ollama and OpenRouter,
// then an explicit config value wins over both.
func switchContextWindowSize(ctx context.Context, cfg config.Config, info provider.Info, baseURL string) int64 {
	ctxWindowSize := provider.ContextWindowSizeFor(info.Provider, info.Model)
	if info.Ollama {
		if n := provider.OllamaContextWindowSize(ctx, baseURL, info.Model); n > 0 {
			ctxWindowSize = n
		}
	}
	if info.Provider == "openrouter" {
		if n := provider.OpenRouterContextWindowSize(ctx, baseURL, info.Model); n > 0 {
			ctxWindowSize = n
		}
	}
	// An explicit config value wins: the embedded catalog does not cover every
	// provider's models, and auto-compaction needs a real window to work from.
	if cfg.ContextWindow > 0 {
		ctxWindowSize = cfg.ContextWindow
	}
	return ctxWindowSize
}

// switchedModelName hands back a name that re-resolves to the same endpoint.
// Resolve strips the ollama/ prefix from info.Model, and this answer is what
// the TUI stores as the current model and re-resolves on the next switch — so
// returning the bare name would drop the one part of the spelling that says
// "local", and a cloud-tagged model would move to api.ollama.com behind the
// user's back the moment a key was set. The same applies to agentgateway
// models, whose IDs carry a "-cloud" tag that would otherwise route them to
// Ollama.
func switchedModelName(info provider.Info) string {
	if info.LocalOllama {
		return "ollama/" + info.Model
	}
	if info.Provider == "agentgateway" {
		return "agentgateway/" + info.Model
	}
	// openrouter/ for the same reason: its IDs are "<vendor>/<model>", and a
	// saved "openai/gpt-5" would resolve as native OpenAI's "gpt-5" on restart.
	if info.Provider == "openrouter" {
		return "openrouter/" + info.Model
	}
	// fm/ too: "system" and "pcc" carry no provider hint on their own, so
	// returning the bare name would re-resolve to "unknown model" on the next
	// switch — or, worse, to whatever else claimed the word.
	if info.Provider == "fm" {
		return "fm/" + info.Model
	}
	return info.Model
}

// planAutoFixEnabled resolves the tri-state planAutoFix config value. The
// default is on: a plan that fails the PDD contract should repair itself rather
// than wait for a human to notice. An explicit false in config.json turns it
// off.
func planAutoFixEnabled(cfg config.Config) bool {
	if cfg.PlanAutoFix == nil {
		return true
	}
	return *cfg.PlanAutoFix
}
