package appinit

import (
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/extension"
	"github.com/dimetron/pi-go/internal/lsp"
	"github.com/dimetron/pi-go/internal/tools"
)

// CallbackOptions selects the optional stages of the callback chains.
type CallbackOptions struct {
	Config   config.Config
	Provider string
	// Sandbox backs the read-image before-model callback. Nil skips it.
	Sandbox *tools.Sandbox
	// LSP adds the LSP after-tool stage. Nil skips it.
	LSP *lsp.Manager
	// Memory adds the memory-observation stage. Nil skips it.
	Memory llmagent.AfterToolCallback
	// Reporter forwards tool start/end to a protocol client (the ACP stream
	// proxy). Nil skips it.
	Reporter extension.ToolCallReporter
	// Permission is the policy callback. It is appended last: ADK stops the
	// before-tool list at the first callback that returns a result, so user
	// hooks still run for a call that permission then refuses. Nil skips it.
	Permission llmagent.BeforeToolCallback
}

// Callbacks is the wired chain handed to agent.Config.
type Callbacks struct {
	BeforeTool  []llmagent.BeforeToolCallback
	AfterTool   []llmagent.AfterToolCallback // already composed: at most one entry
	BeforeModel []llmagent.BeforeModelCallback
	AfterModel  []llmagent.AfterModelCallback

	// Deduper is shared with the auto-compact hook.
	Deduper *tools.ResultDeduper
	// CompactMetrics is read by the TUI context gauge.
	CompactMetrics *tools.CompactMetrics
}

// BuildCallbacks assembles the tool and model callback chains in their one
// fixed order (see the package comment).
//
// Dedup runs BEFORE the compactor so its equality test compares the bytes the
// tool produced: compaction is lossy, and hashing the truncated form would
// report a changed file as "content is unchanged".
func BuildCallbacks(o CallbackOptions) Callbacks {
	hooks := ConvertHooks(o.Config.Hooks)
	tracingBefore, tracingAfter := extension.BuildTracingCallbacks()

	var before []llmagent.BeforeToolCallback
	before = append(before, tracingBefore...)
	before = append(before, extension.BuildBeforeToolCallbacks(hooks)...)

	var after []llmagent.AfterToolCallback
	after = append(after, extension.BuildAfterToolCallbacks(hooks)...)
	after = append(after, tracingAfter...)

	if o.Reporter != nil {
		repBefore, repAfter := extension.BuildToolCallCallbacks(o.Reporter)
		before = append(before, repBefore...)
		after = append(after, repAfter...)
	}
	before = append(before, refuseCanceled)
	if o.Permission != nil {
		before = append(before, o.Permission)
	}

	if o.LSP != nil {
		after = append(after, lsp.BuildLSPAfterToolCallback(o.LSP))
	}
	deduper := tools.NewResultDeduper()
	metrics := tools.NewCompactMetrics()
	after = append(after,
		tools.BuildDedupCallback(deduper),
		tools.BuildCompactorCallback(CompactorConfigFrom(o.Config), metrics))
	if o.Memory != nil {
		after = append(after, o.Memory)
	}

	llmBefore, llmAfter := extension.BuildLLMTracingCallbacks(o.Provider)
	if o.Sandbox != nil {
		// Inject image bytes (screenshots) as visible InlineData parts.
		llmBefore = append(llmBefore, extension.BuildReadImageCallback(o.Sandbox, o.Provider))
	}

	return Callbacks{
		BeforeTool:     before,
		AfterTool:      extension.ComposeAfterToolChain(after),
		BeforeModel:    llmBefore,
		AfterModel:     llmAfter,
		Deduper:        deduper,
		CompactMetrics: metrics,
	}
}

// refuseCanceled answers a call whose turn was stopped before it started. ADK
// still runs the rest of a batch after a cancel, because every call needs a
// response, and most tools (write, edit) do not look at the context.
func refuseCanceled(ctx agent.Context, _ tool.Tool, _ map[string]any) (map[string]any, error) {
	if ctx.Err() == nil {
		return nil, nil
	}
	return map[string]any{"error": "not run: the turn was stopped before this call started", "kind": "canceled", "retryable": false}, nil
}

// ConvertHooks converts config.HookConfig to extension.HookConfig.
func ConvertHooks(cfgHooks []config.HookConfig) []extension.HookConfig {
	hooks := make([]extension.HookConfig, len(cfgHooks))
	for i, h := range cfgHooks {
		hooks[i] = extension.HookConfig{
			Event:   h.Event,
			Command: h.Command,
			Tools:   h.Tools,
			Timeout: h.Timeout,
		}
	}
	return hooks
}

// CompactorConfigFrom overlays the configured compactor settings on the
// defaults, ignoring zero values so an unset field keeps its default.
func CompactorConfigFrom(cfg config.Config) tools.CompactorConfig {
	compactorCfg := tools.DefaultCompactorConfig()
	if cfg.Compactor == nil {
		return compactorCfg
	}
	if cfg.Compactor.Enabled != nil {
		compactorCfg.Enabled = *cfg.Compactor.Enabled
	}
	if cfg.Compactor.SourceCodeFiltering != "" {
		compactorCfg.SourceCodeFiltering = cfg.Compactor.SourceCodeFiltering
	}
	if cfg.Compactor.MaxChars > 0 {
		compactorCfg.MaxChars = cfg.Compactor.MaxChars
	}
	if cfg.Compactor.MaxLines > 0 {
		compactorCfg.MaxLines = cfg.Compactor.MaxLines
	}
	return compactorCfg
}
