package run

// Effect says whether a tool changes anything outside its own result.
type Effect int

const (
	// Mutates is the zero value on purpose: a tool nobody classified may
	// write, so it is treated as writing.
	Mutates Effect = iota
	// ReadOnly tools only observe.
	ReadOnly
)

// EffectFunc classifies a tool by the name it registers.
type EffectFunc func(toolName string) Effect

// readOnlyTools are the built-in tools that never write. Anything else,
// including every MCP and A2A tool, is Mutates until an adapter says otherwise
// (HubConfig.Effects).
var readOnlyTools = map[string]bool{
	"read": true, "read_image": true, "find": true, "grep": true, "ripgrep": true,
	"ls": true, "tree": true,
	"git-file-diff": true, "git-overview": true, "git-hunk": true,
	"lsp-diagnostics": true, "lsp-definition": true, "lsp-references": true,
	"lsp-hover": true, "lsp-symbols": true, "lsp-workspace-symbol": true,
	"mem-search": true, "mem-timeline": true, "mem-get": true,
	"session-stats": true, "web_search": true, "fetch_docs": true,
	"bash_wait": true,
}

// DefaultEffects classifies the built-in tools; unknown names are Mutates.
func DefaultEffects(name string) Effect {
	if readOnlyTools[name] {
		return ReadOnly
	}
	return Mutates
}
