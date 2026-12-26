package appinit

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	adktool "google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/extension"
	"github.com/dimetron/pi-go/internal/lsp"
	"github.com/dimetron/pi-go/internal/memory"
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

	// Warn reports a non-fatal problem (optional tool construction failed).
	// Nil logs through slog. The TUI must pass a no-op: stderr is its screen.
	Warn func(format string, args ...any)
}

// Runtime is what Build produces for agent.Config.
type Runtime struct {
	Tools    []adktool.Tool
	Toolsets []adktool.Toolset
	Callbacks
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

	if o.Orchestrator != nil {
		agentTools, aErr := tools.AgentTools(o.Orchestrator, o.AgentEvent)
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

	cbOpts := CallbackOptions{
		Config:   o.Config,
		Provider: o.Provider,
		Sandbox:  o.Sandbox,
		LSP:      o.LSP,
		Reporter: o.ToolReporter,
	}
	if o.MemoryRecorder != nil {
		cbOpts.Memory = o.MemoryRecorder.AfterTool
	}
	return &Runtime{Tools: all, Toolsets: o.Toolsets, Callbacks: BuildCallbacks(cbOpts)}, nil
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
