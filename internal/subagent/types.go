package subagent

import (
	"fmt"
	"time"

	"github.com/dimetron/pi-go/internal/session"
)

// SpawnInput is the input to spawn a subagent with an AgentConfig.
type SpawnInput struct {
	Agent        AgentConfig `json:"agent"`                   // Agent configuration
	Prompt       string      `json:"prompt"`                  // Task prompt for the agent
	Worktree     *bool       `json:"worktree,omitempty"`      // Override worktree setting
	WorktreeName string      `json:"worktree_name,omitempty"` // Optional worktree/branch name prefix
	// WorktreeBase is the commit the worktree's branch starts at (a branch, tag,
	// sha, or `HEAD~2`). Empty means HEAD, which is the behavior every existing
	// caller gets. It exists for readers that need to see a committed change: a
	// worktree branched from HEAD shows an empty diff, so a review of an
	// already-merged PR has nothing to read. Ignored when WorkDir is set.
	WorktreeBase string   `json:"worktree_base,omitempty"`
	WorkDir      string   `json:"work_dir,omitempty"`     // Override working directory (e.g. existing worktree path)
	Background   bool     `json:"background,omitempty"`   // Run in background
	SkipCleanup  bool     `json:"skip_cleanup,omitempty"` // Don't auto-cleanup worktree on completion
	Env          []string `json:"env,omitempty"`          // Additional environment variables
	MaxRetries   int      `json:"max_retries,omitempty"`  // Max retry attempts on crash (default 0, max 3)
	Timeout      int      `json:"timeout,omitempty"`      // Absolute timeout override in milliseconds

	// Attribution records where the spawned agent sits in a run tree. The
	// orchestrator forwards it through the environment; the child writes it
	// onto its own session metadata. Nil for spawns that are not part of one.
	Attribution *session.AgentContext `json:"attribution,omitempty"`
}

// AgentInput is the legacy input to spawn a subagent (deprecated, use SpawnInput).
// It is kept for backward compatibility with existing callers.
// Convert to SpawnInput using ToSpawnInput() which looks up the bundled agent.
type AgentInput struct {
	Type         string `json:"type"`                    // Agent type name
	Prompt       string `json:"prompt"`                  // Task prompt for the agent
	Worktree     *bool  `json:"worktree,omitempty"`      // Override worktree setting
	WorktreeName string `json:"worktree_name,omitempty"` // Optional worktree/branch name prefix
	// WorktreeBase is the commit the worktree's branch starts at. Empty means
	// HEAD; see SpawnInput.WorktreeBase.
	WorktreeBase string `json:"worktree_base,omitempty"`
	WorkDir      string `json:"work_dir,omitempty"`     // Override working directory (e.g. existing worktree path)
	Background   bool   `json:"background,omitempty"`   // Run in background
	SkipCleanup  bool   `json:"skip_cleanup,omitempty"` // Deprecated: worktree cleanup is always deferred to the caller or shutdown
	Timeout      int    `json:"timeout,omitempty"`      // Absolute timeout override in milliseconds

	// Attribution records where the spawned agent sits in a run tree.
	Attribution *session.AgentContext `json:"attribution,omitempty"`
}

// ToSpawnInput converts a legacy AgentInput to the new SpawnInput format.
// It looks up the agent config from bundled agents.
func (a AgentInput) ToSpawnInput() (SpawnInput, error) {
	// Look up the agent from bundled agents
	bundled, err := LoadBundledAgents()
	if err != nil {
		return SpawnInput{}, fmt.Errorf("loading bundled agents: %w", err)
	}

	var agent AgentConfig
	found := false
	for _, cfg := range bundled {
		if cfg.Name == a.Type {
			agent = cfg
			found = true
			break
		}
	}
	if !found {
		return SpawnInput{}, fmt.Errorf("unknown agent type %q; valid types: explore, plan, designer, task, quick-task, worker, code-reviewer, spec-reviewer, memory-compressor", a.Type)
	}

	return SpawnInput{
		Agent:        agent,
		Prompt:       a.Prompt,
		Worktree:     a.Worktree,
		WorktreeName: a.WorktreeName,
		WorktreeBase: a.WorktreeBase,
		WorkDir:      a.WorkDir,
		Background:   a.Background,
		SkipCleanup:  a.SkipCleanup,
		Timeout:      a.Timeout,
		Attribution:  a.Attribution,
	}, nil
}

// AgentOutput is the result of a completed subagent.
type AgentOutput struct {
	AgentID  string `json:"agent_id"`
	Type     string `json:"type"`
	Result   string `json:"result"`
	Error    string `json:"error,omitempty"`
	Duration string `json:"duration"`
}

// AgentStatus represents the current state of a subagent.
type AgentStatus struct {
	AgentID   string    `json:"agent_id"`
	Type      string    `json:"type"`
	Status    string    `json:"status"` // "running", "completed", "failed", "canceled", "killed"
	Prompt    string    `json:"prompt"`
	StartedAt time.Time `json:"started_at"`
	Duration  string    `json:"duration,omitempty"`
}

// Event is a streaming event from a subagent process.
type Event struct {
	Type       string `json:"type"`                 // "text_delta", "tool_call", "tool_result", "message_end", "error"
	Content    string `json:"content,omitempty"`    // Text content for text_delta; tool name for tool_call; JSON for tool_result
	Error      string `json:"error,omitempty"`      // Error message for error events
	SessionID  string `json:"session_id,omitempty"` // Subprocess session ID (from message_start)
	StopReason string `json:"stopReason,omitempty"` // ACP stopReason on message_end
	ToolArgs   any    `json:"tool_input,omitempty"` // Tool arguments for tool_call (from pi --mode json)
	Status     string `json:"status,omitempty"`     // Final status for run_done events
	// Usage is the child's provider-reported token usage, set on message_end
	// only and only for pi children. ACP and codex subagents leave it nil.
	Usage *Usage `json:"usage,omitempty"`
}

// Usage is the token usage a pi child reports on its message_end event. The
// field names match the child's JSONL (internal/cli jsonUsage).
type Usage struct {
	InputTokens   int     `json:"input_tokens"`
	OutputTokens  int     `json:"output_tokens"`
	CachedTokens  int     `json:"cached_tokens"`
	ThoughtTokens int     `json:"thought_tokens,omitempty"`
	TotalTokens   int     `json:"total_tokens"`
	CostUSD       float64 `json:"cost_usd,omitempty"`
}

// IsZero reports whether nothing was recorded.
func (u Usage) IsZero() bool { return u == Usage{} }

// Add returns the sum of u and o.
func (u Usage) Add(o Usage) Usage {
	return Usage{
		InputTokens:   u.InputTokens + o.InputTokens,
		OutputTokens:  u.OutputTokens + o.OutputTokens,
		CachedTokens:  u.CachedTokens + o.CachedTokens,
		ThoughtTokens: u.ThoughtTokens + o.ThoughtTokens,
		TotalTokens:   u.TotalTokens + o.TotalTokens,
		CostUSD:       u.CostUSD + o.CostUSD,
	}
}
