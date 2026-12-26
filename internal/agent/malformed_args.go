package agent

import (
	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/provider"
)

// rejectMalformedToolArgs is the first before-tool callback of every agent. A
// provider adapter marks a tool call whose JSON arguments did not parse (a
// stream cut off at the output-token cap) with provider.MalformedToolArgsKey;
// this turns the mark into the tool's result, so the model reads the error and
// retries instead of the tool running with no arguments.
func rejectMalformedToolArgs(_ adkagent.Context, _ tool.Tool, args map[string]any) (map[string]any, error) {
	if msg, ok := provider.ToolArgsError(args); ok {
		return map[string]any{"error": msg}, nil
	}
	return nil, nil
}

// withMalformedArgsGuard puts the guard ahead of the configured callbacks: ADK
// stops at the first callback that returns a result, so no hook or approval
// prompt runs for a call that will not execute.
func withMalformedArgsGuard(cbs []BeforeToolCallback) []BeforeToolCallback {
	return append([]BeforeToolCallback{rejectMalformedToolArgs}, cbs...)
}
