package appinit

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	adksession "google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/extension"
	"github.com/dimetron/pi-go/internal/lsp"
	"github.com/dimetron/pi-go/internal/memory"
	"github.com/dimetron/pi-go/internal/permission"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/subagent"
	"github.com/dimetron/pi-go/internal/tools"
)

// NewSandbox opens the sandbox for root and grants the agent ~/.pi-go (logs,
// sessions, config) with its protected paths. A failure to add ~/.pi-go is not
// fatal: it is returned as warn for the caller to report in its own way (stderr
// for the CLI, nowhere for the TUI, which owns the screen).
func NewSandbox(root, worktree string) (sb *tools.Sandbox, warn error, err error) {
	sb, err = tools.NewSandbox(root, worktree)
	if err != nil {
		return nil, nil, fmt.Errorf("creating sandbox: %w", err)
	}
	if home, hErr := os.UserHomeDir(); hErr == nil {
		if aErr := sb.AddExtraDir(filepath.Join(home, ".pi-go"), tools.WithProtected(tools.PiHomeProtected()...)); aErr != nil {
			warn = fmt.Errorf("could not add ~/.pi-go to sandbox: %w", aErr)
		}
	}
	return sb, warn, nil
}

// Options is everything a front end hands to Build. Resources are owned and
// closed by the caller.
type Options struct {
	Config   config.Config
	Provider string

	Sandbox *tools.Sandbox
	BashSup *tools.BashSupervisor
	// WebSearch adds the opt-in web search tool (--web-search).
	WebSearch bool
	// CoreOptions are further tools.CoreOption values (the TUI's goal tool).
	CoreOptions []tools.CoreOption

	// Orchestrator adds the subagent tools; AgentEvent receives their events
	// (nil drops them). A nil Orchestrator skips the tools.
	Orchestrator *subagent.Orchestrator
	AgentEvent   tools.AgentEventCallback

	// LSP adds the LSP after-tool stage and, when a server is installed, the
	// LSP tools at LSPMode. LSP tool declarations are billed on every request,
	// so they are advertised only when they can work.
	LSP     *lsp.Manager
	LSPMode tools.LSPMode

	// MemoryStore adds the memory tools; MemoryRecorder adds the observation
	// stage. Both nil means memory is off.
	MemoryStore    memory.Store
	MemoryRecorder *MemoryRecorder

	// ToolReporter is the protocol client's view of tool calls (ACP stream
	// proxy). Nil for front ends that render tool calls themselves.
	ToolReporter extension.ToolCallReporter

	// ExtraTools and Toolsets are what only this front end owns: palace tools,
	// MCP servers, kagent.
	ExtraTools []adktool.Tool
	Toolsets   []adktool.Toolset

	// Sessions is the session service the agent will persist to. With it,
	// Build installs the run session's model callbacks (see [RunDeps]); the
	// same service must be given to agent.Config.SessionService. Nil leaves
	// them out, and Runtime.Run is then nil.
	Sessions adksession.Service
	// MaxSteps is the model-call allowance of one user input: 0 uses
	// Config.MaxSteps, then the run session's default; negative is unlimited.
	MaxSteps int

	// Approver answers "ask" permission rules (TUI prompt, ACP
	// RequestPermission). Nil means every "ask" is a denial, which is what
	// headless modes, pirpc/jsonrpc and A2A want. It is never called for
	// ACP/codex subagents: they run their own tools and are not covered.
	Approver permission.Approver
	// PermissionStore is where "always" answers persist. Empty uses
	// permission.StorePath(); a front end or test may point it elsewhere.
	PermissionStore string
	// Logf receives permission diagnostics. It must not write to stdout or
	// stderr (the TUI owns them); nil drops them.
	Logf func(format string, args ...any)

	// Warn reports a non-fatal problem (optional tool construction failed).
	// Nil logs through slog. The TUI must pass a no-op: stderr is its screen.
	Warn func(format string, args ...any)
}

// Runtime is what Build produces for agent.Config.
type Runtime struct {
	Tools    []adktool.Tool
	Toolsets []adktool.Toolset
	Callbacks
	// Run drives the agent through internal/run; nil when Options.Sessions
	// was not set. A nil *RunDeps is valid for NewSession.
	Run *RunDeps
	// Permission is the policy installed last in the before-tool chain.
	Permission *permission.Policy
	// Background owns the background subagent runs; nil without an
	// Orchestrator. The front end connects it: SetSink(run.BackgroundSink(sess))
	// for a long-lived session, HoldResults for a request-scoped protocol, and
	// Shutdown on every exit path.
	Background *tools.BackgroundRegistry
}

// Build assembles the tool list and callback chains. Tool order: core, bash
// control, subagent, memory, extra, LSP.
func Build(o Options) (*Runtime, error) {
	warn := o.Warn
	if warn == nil {
		warn = func(format string, args ...any) { slog.Warn(fmt.Sprintf(format, args...)) }
	}
	if o.Sandbox == nil || o.BashSup == nil {
		return nil, fmt.Errorf("appinit: sandbox and bash supervisor are required")
	}
	coreOpts := []tools.CoreOption{tools.WithBashSupervisor(o.BashSup)}
	if o.WebSearch {
		coreOpts = append(coreOpts, tools.WithWebSearch())
	}
	coreOpts = append(coreOpts, o.CoreOptions...)
	all, err := tools.CoreTools(o.Sandbox, coreOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating core tools: %w", err)
	}
	bashCtl, err := tools.BashControlTools(o.BashSup)
	if err != nil {
		return nil, fmt.Errorf("creating bash control tools: %w", err)
	}
	all = append(all, bashCtl...)

	var bg *tools.BackgroundRegistry
	if o.Orchestrator != nil {
		bg = tools.NewBackgroundRegistry()
		agentTools, aErr := tools.AgentTools(o.Orchestrator, o.AgentEvent, tools.WithBackground(bg))
		if aErr != nil {
			return nil, fmt.Errorf("creating agent tools: %w", aErr)
		}
		all = append(all, agentTools...)
	}
	if o.MemoryStore != nil {
		memTools, mErr := tools.MemoryTools(o.MemoryStore)
		if mErr != nil {
			// Memory is optional: run without its tools.
			warn("memory tools disabled: %v", mErr)
		} else {
			all = append(all, memTools...)
		}
	}
	all = append(all, o.ExtraTools...)
	if o.LSP != nil && o.LSP.AnyAvailable() {
		lspTools, lErr := tools.LSPToolsFor(o.LSP, o.Sandbox, o.LSPMode)
		if lErr != nil {
			return nil, fmt.Errorf("creating LSP tools: %w", lErr)
		}
		all = append(all, lspTools...)
	}

	pol, err := newPolicy(o)
	if err != nil {
		if bg != nil {
			bg.Shutdown()
		}
		return nil, err
	}
	cbOpts := CallbackOptions{
		Permission: pol.BeforeToolCallback(),
		Config:     o.Config,
		Provider:   o.Provider,
		Sandbox:    o.Sandbox,
		LSP:        o.LSP,
		Reporter:   o.ToolReporter,
	}
	if o.MemoryRecorder != nil {
		cbOpts.Memory = o.MemoryRecorder.AfterTool
	}
	rt := &Runtime{Tools: all, Toolsets: o.Toolsets, Callbacks: BuildCallbacks(cbOpts), Permission: pol, Background: bg}
	if o.Sessions != nil {
		var effects run.CallEffectFunc
		if o.Orchestrator != nil {
			effects = SubagentEffects(o.Orchestrator)
		}
		rt.Run = wireRun(&rt.Callbacks, o.Sessions, ResolveMaxSteps(o.Config, o.MaxSteps), effects)
		rt.Run.Background = bg
	}
	return rt, nil
}

// MCPServerConfigs converts cfg.MCP servers to the extension's form.
func MCPServerConfigs(cfg config.Config) []extension.MCPServerConfig {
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

// BuildToolsets assembles the external toolsets configured for a run: MCP
// servers, A2A agents and llms.txt documentation sources.
func BuildToolsets(cfg config.Config) []adktool.Toolset {
	var toolsets []adktool.Toolset
	if servers := MCPServerConfigs(cfg); len(servers) > 0 {
		mcpToolsets, _ := extension.BuildMCPToolsets(servers)
		toolsets = append(toolsets, mcpToolsets...)
	}
	if cfg.A2A != nil && len(cfg.A2A.Agents) > 0 {
		toolsets = append(toolsets, tools.NewA2AToolset(cfg.A2A))
	}
	if llms := cfg.LLMSSources(); llms != nil {
		toolsets = append(toolsets, tools.NewLLMSCachedToolset(llms))
	}
	return toolsets
}

// newPolicy builds the permission policy from the user's and (trusted)
// project's rules. A malformed rule fails startup with the rule named, rather
// than being ignored.
func newPolicy(o Options) (*permission.Policy, error) {
	store := o.PermissionStore
	if store == "" {
		if p, err := permission.StorePath(); err == nil {
			store = p
		}
	}
	pol, err := permission.New(permission.Options{
		Cwd:          o.Sandbox.Dir(),
		UserRules:    o.Config.Permissions,
		ProjectRules: o.Config.ProjectPermissions,
		Approver:     o.Approver,
		StorePath:    store,
		Logf:         o.Logf,
	})
	if err != nil {
		return nil, fmt.Errorf("invalid permissions config: %w", err)
	}
	return pol, nil
}
