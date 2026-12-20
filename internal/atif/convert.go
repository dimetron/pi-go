package atif

import (
	"strings"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// ConvertEvent converts a session.Event into zero or more ATIF Steps.
// The stepID parameter is the starting step ID; returned steps are numbered
// sequentially from stepID.
func ConvertEvent(event *session.Event, stepID int) []Step {
	if event == nil || event.Content == nil || len(event.Content.Parts) == 0 {
		return nil
	}

	step := Step{
		StepID:    stepID,
		Timestamp: event.Timestamp.Format(time.RFC3339Nano),
		Source:    mapSource(event),
	}

	var texts, thoughts, failed []string
	for _, part := range event.Content.Parts {
		if part == nil {
			continue
		}
		switch {
		case part.Text == "":
		case part.Thought:
			thoughts = append(thoughts, part.Text)
		default:
			texts = append(texts, part.Text)
		}
		appendToolCall(&step, part.FunctionCall)
		appendObservation(&step, part.FunctionResponse)
		if part.FunctionResponse != nil {
			if _, isError := toolError(part.FunctionResponse.Response); isError {
				failed = append(failed, step.Observation.Results[len(step.Observation.Results)-1].SourceCallID)
			}
		}
	}

	step.Message = buildMessage(texts)
	step.Metrics = metricsV1(event.UsageMetadata)
	if step.Source == "agent" {
		// Reasoning and the serving model describe a model call.
		step.ReasoningContent = strings.Join(thoughts, "\n")
		step.ModelName = event.ModelVersion
	}
	if len(failed) > 0 {
		// v1.6 has no field for a failed tool call; v2 does (Action.errored).
		step.Extra = map[string]any{"errored_call_ids": failed}
	}

	// Skip steps with no meaningful content.
	if step.Message == "" && step.ReasoningContent == "" && len(step.ToolCalls) == 0 && step.Observation == nil {
		return nil
	}

	return []Step{step}
}

// appendToolCall records a function call on the step. Nil calls are ignored,
// and nil arguments become an empty map so the emitted JSON always carries an
// object rather than null.
func appendToolCall(step *Step, call *genai.FunctionCall) {
	if call == nil {
		return
	}
	tc := ToolCall{
		ToolCallID:   call.ID,
		FunctionName: call.Name,
		Arguments:    call.Args,
	}
	if tc.Arguments == nil {
		tc.Arguments = make(map[string]any)
	}
	step.ToolCalls = append(step.ToolCalls, tc)
}

// appendObservation records a function response on the step, creating the
// observation on first use so steps without results keep it nil. Nil responses
// are ignored.
func appendObservation(step *Step, resp *genai.FunctionResponse) {
	if resp == nil {
		return
	}
	if step.Observation == nil {
		step.Observation = &Observation{}
	}
	result := ObservationResult{
		SourceCallID: resp.ID,
		Content:      resp.Response,
	}
	// Fall back to Name if ID is empty.
	if result.SourceCallID == "" {
		result.SourceCallID = resp.Name
	}
	step.Observation.Results = append(step.Observation.Results, result)
}

// mapSource converts session event author to ATIF source.
func mapSource(event *session.Event) string {
	if event == nil {
		return "system"
	}
	switch event.Author {
	case "user":
		return "user"
	case "model", "pi", "assistant", "agent":
		return "agent"
	}

	// Prefer explicit content role when available; some runtimes persist model
	// events with non-standard authors (e.g. "pi").
	if event.Content != nil {
		switch strings.ToLower(strings.TrimSpace(event.Content.Role)) {
		case "model", "assistant":
			return "agent"
		}
	}

	// Fallback for completed model turns that carry visible text but may have a
	// custom author label. This keeps final answers visible in ATIF consumers.
	if event.Content != nil && event.TurnComplete && strings.EqualFold(strings.TrimSpace(string(event.FinishReason)), "STOP") {
		for _, part := range event.Content.Parts {
			if part != nil && part.Text != "" && !part.Thought {
				return "agent"
			}
		}
	}

	return "system"
}

// buildMessage converts text parts into the appropriate message value.
// Single text → plain string; multiple texts → []ContentPart; no text → "".
func buildMessage(texts []string) any {
	switch len(texts) {
	case 0:
		return ""
	case 1:
		return texts[0]
	default:
		parts := make([]ContentPart, len(texts))
		for i, t := range texts {
			parts[i] = ContentPart{Type: "text", Text: t}
		}
		return parts
	}
}

// metricsV1 maps provider usage onto the v1 metric names. Completion tokens
// include reasoning tokens, as they do in the v2 mapping (see stepMetrics).
func metricsV1(u *genai.GenerateContentResponseUsageMetadata) *Metrics {
	if u == nil {
		return nil
	}
	if u.PromptTokenCount == 0 && u.CandidatesTokenCount == 0 && u.ThoughtsTokenCount == 0 {
		return nil
	}
	return &Metrics{
		PromptTokens:     int(max(u.PromptTokenCount, u.CachedContentTokenCount)),
		CompletionTokens: int(u.CandidatesTokenCount) + int(u.ThoughtsTokenCount),
		CachedTokens:     int(u.CachedContentTokenCount),
	}
}
