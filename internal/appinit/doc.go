// Package appinit is the composition root for the agent's tools, toolsets and
// tool/model callbacks. The non-interactive CLI, the TUI and the ACP/A2A
// servers all build their agent through [Build], so a capability added here
// reaches every front end and none can silently lack one (ACP once ran without
// dedup, the compactor, tracing and memory because it kept its own list).
//
// A front end passes only what genuinely differs: its resources (sandbox, bash
// supervisor, orchestrator, LSP manager, memory), an [Options.ToolReporter]
// (the ACP stream proxy), and extra tools/toolsets it alone owns. Approvers and
// event sinks are wired through the resources they belong to (the bash
// supervisor's sink, the agent-event callback).
//
// Callback order, fixed here and nowhere else:
//
//	before-tool: tracing → user hooks → tool reporter → (permission, not yet)
//	after-tool:  hooks → tracing → reporter → LSP → dedup → compactor → memory
//
// The after-tool list is folded with extension.ComposeAfterToolChain because
// ADK runs only the first after-tool callback that returns a result.
package appinit
