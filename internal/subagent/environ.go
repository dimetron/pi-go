package subagent

import (
	"os"
	"strconv"
	"strings"
)

// DefaultEnvAllowlist is the set of environment variable prefixes and exact names
// that are passed through to subagent processes. Everything else is filtered out
// for security — subagents should not inherit secrets, credentials, or tokens
// unless explicitly allowed.
var DefaultEnvAllowlist = []string{
	// System essentials.
	"HOME",
	"USER",
	"LOGNAME",
	"SHELL",
	"PATH",
	"LANG",
	"LC_", // prefix: LC_ALL, LC_CTYPE, etc.
	"TERM",
	"TMPDIR",
	"XDG_", // prefix: XDG_CONFIG_HOME, etc.
	"EDITOR",
	"VISUAL",

	// Go toolchain.
	"GOPATH",
	"GOROOT",
	"GOBIN",
	"GOPROXY",
	"GONOSUMCHECK",
	"GONOSUMDB",
	"GOPRIVATE",
	"GOFLAGS",
	"CGO_ENABLED",

	// Git.
	"GIT_", // prefix: GIT_DIR, GIT_WORK_TREE, GIT_AUTHOR_*, etc.
	"SSH_AUTH_SOCK",

	// pi-go specific.
	"PI_", // prefix: PI_SUBAGENT_TIMEOUT_MS, PI_SUBAGENT_CONCURRENCY, etc.

	// LLM provider API keys and base URLs — required for subagent pi processes.
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_AUTH_TOKEN",
	"ANTHROPIC_BASE_URL",
	"OPENAI_API_KEY",
	"OPENAI_BASE_URL",
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY", // legacy fallback
	"GEMINI_BASE_URL",
	"AGENTGATEWAY_API_KEY",
	"AGENTGATEWAY_BASE_URL",
	"OLLAMA_HOST", // Ollama server address override.
	"CODEX_HOME",  // Codex CLI config/state dir — its auth lives here.

	// Common dev tools.
	"DOCKER_HOST",
	"KUBECONFIG",
	"NODE_PATH",
	"PYTHONPATH",
}

// FilterEnv returns a filtered copy of the current process environment,
// keeping only variables that match the allowlist. Entries are matched by
// exact name or by prefix (allowlist entries ending with "_" match any
// variable starting with that prefix).
func FilterEnv(allowlist []string) []string {
	if allowlist == nil {
		allowlist = DefaultEnvAllowlist
	}

	env := os.Environ()
	filtered := make([]string, 0, len(env)/2)

	for _, entry := range env {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if matchesAllowlist(name, allowlist) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

// ChildEnv returns the environment for a spawned subagent: the allowlisted
// parent environment, with the concurrency budget replaced by this process's
// share for its children.
//
// The override is the point. PI_ is a forwarded prefix, so without it the
// parent's budget is inherited verbatim — and because each spawned agent is a
// pi process that builds its own pool, an inherited budget is a fresh
// allowance per process rather than a shared one. Total concurrency then grows
// as depth x budget, which is how eight agents ended up in flight against a
// per-minute token limit.
func ChildEnv(parentBudget int) []string {
	env := FilterEnv(nil)
	child := childConcurrency(parentBudget)

	prefix := ConcurrencyEnvVar + "="
	depthPrefix := EnvDepth + "="
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) || strings.HasPrefix(entry, depthPrefix) {
			continue // replaced below, never inherited unchanged
		}
		out = append(out, entry)
	}
	out = append(out, prefix+strconv.Itoa(child))
	return append(out, depthPrefix+strconv.Itoa(Depth()+1))
}

// matchesAllowlist checks if an env var name matches any entry in the allowlist.
// Allowlist entries ending with "_" are treated as prefixes.
func matchesAllowlist(name string, allowlist []string) bool {
	for _, entry := range allowlist {
		if strings.HasSuffix(entry, "_") {
			// Prefix match.
			if strings.HasPrefix(name, entry) {
				return true
			}
		} else {
			// Exact match.
			if name == entry {
				return true
			}
		}
	}
	return false
}
