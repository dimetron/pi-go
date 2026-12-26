package autocompact

import (
	"context"
	"errors"

	"github.com/dimetron/pi-go/internal/agent"
	pisession "github.com/dimetron/pi-go/internal/session"
)

// ForceCompact returns a function that summarizes a session's history now,
// whatever the token meter says. The run session calls it when the provider
// rejected a request as too large: the meter was wrong or absent, and the
// thresholds in BuildHook cannot be trusted. It reports the same outcome line
// BuildHook does.
//
// It returns nil when there is no session service to compact.
func ForceCompact(deps Deps) func(ctx context.Context, sessionID string) (string, error) {
	if deps.SessionSvc == nil {
		return nil
	}
	return func(ctx context.Context, sessionID string) (string, error) {
		if sessionID == "" {
			return "", errors.New("compact: empty session id")
		}
		summarizer := pisession.SimpleSummarizer
		if deps.SummarizerLLM != nil {
			summarizer = pisession.LLMSummarizer(ctx, deps.SummarizerLLM)
		}
		// Claiming the window is full is what forces the summarize branch.
		const window = 1_000_000
		cfg := deps.Cfg
		cfg.Enabled = true
		outcome, err := deps.SessionSvc.AutoCompact(
			sessionID, agent.AppName, agent.DefaultUserID,
			window, window, cfg, summarizer,
		)
		if err != nil {
			return "", err
		}
		if deps.Tracker != nil && outcome.Action == pisession.CompactionSummarize {
			deps.Tracker.SetLastPromptTokens(int64(outcome.TokensAfter))
		}
		if outcome.Action == pisession.CompactionSummarize && deps.Deduper != nil {
			deps.Deduper.Reset()
		}
		msg := outcome.String()
		deps.report(msg)
		return msg, nil
	}
}
