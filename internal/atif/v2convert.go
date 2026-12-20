package atif

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// CompactionSummaryEventID is the ID session compaction gives the summary
// event that replaces compacted history. It repeats across compactions, so it
// is never used as an ATIF event_id.
const CompactionSummaryEventID = "compaction-summary"

// Stop reasons from the ATIF v2.0 open vocabulary.
const (
	stopCompleted = "completed"
	stopTools     = "tools"
	stopCancelled = "cancelled" //nolint:misspell // the spelling the ATIF vocabulary uses
	stopMaxTokens = "max_tokens"
	stopErrored   = "errored"
	stopRefused   = "refused"
)

// formatTime renders t the way ATIF asks writers to: RFC 3339 in UTC. A zero
// time renders as "" so the field is omitted.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// callTracker hands out action IDs. Most providers give every function call
// an ID and echo it on the response; some give none, and for those the
// tracker synthesizes one and pairs responses with calls by tool name, first
// in first out.
type callTracker struct {
	pending map[string][]string
}

func (c *callTracker) callID(eventID string, index int, call *genai.FunctionCall) string {
	if call.ID != "" {
		return call.ID
	}
	id := fmt.Sprintf("%s:call-%d", eventID, index)
	if c.pending == nil {
		c.pending = make(map[string][]string)
	}
	c.pending[call.Name] = append(c.pending[call.Name], id)
	return id
}

func (c *callTracker) responseID(eventID string, index int, resp *genai.FunctionResponse) string {
	if resp.ID != "" {
		return resp.ID
	}
	if queue := c.pending[resp.Name]; len(queue) > 0 {
		c.pending[resp.Name] = queue[1:]
		return queue[0]
	}
	return fmt.Sprintf("%s:result-%d", eventID, index)
}

// convertEventV2 turns one session event into the ATIF v2 events it stands
// for: at most one step event (the message, reasoning and tool calls) followed
// by one action event per tool result. eventID is the ID of the first event;
// later ones append a suffix so every event_id in the stream is unique.
func convertEventV2(ev *session.Event, eventID string, calls *callTracker) []TrajectoryEvent {
	if ev == nil {
		return nil
	}
	ts := formatTime(ev.Timestamp)
	var out []TrajectoryEvent

	step, results := buildStepV2(ev, eventID, calls)
	if step != nil {
		// Extensions go on the step, not the event: consolidation keeps a
		// step's extensions and drops an event's.
		step.Extensions = adkExtension(ev)
		e := TrajectoryEvent{EventID: eventID, Timestamp: ts, Step: step}
		if step.Source == "agent" {
			// One ADK event is one model response. Saying so stops a
			// consolidator from folding two responses with no stop reason
			// into a single step.
			e.ResponseID = eventID
		}
		out = append(out, e)
	}
	for i := range results {
		id := eventID
		if len(out) > 0 {
			id = fmt.Sprintf("%s:result-%d", eventID, i)
		}
		results[i].EndTime = ts
		out = append(out, TrajectoryEvent{EventID: id, Timestamp: ts, Action: &results[i]})
	}
	return out
}

// buildStepV2 splits an event into its step (nil when the event carries only
// tool results or nothing at all) and the action updates for its tool results.
func buildStepV2(ev *session.Event, eventID string, calls *callTracker) (*StepV2, []Action) {
	step := &StepV2{Source: mapSource(ev)}
	var results []Action

	if ev.Content != nil {
		for i, part := range ev.Content.Parts {
			if part == nil {
				continue
			}
			if part.FunctionResponse != nil {
				results = append(results, resultAction(calls.responseID(eventID, i, part.FunctionResponse), part.FunctionResponse))
				continue
			}
			if part.FunctionCall != nil {
				action := callAction(calls.callID(eventID, i, part.FunctionCall), part.FunctionCall)
				step.Actions = append(step.Actions, action)
				step.Content = append(step.Content, Part{ActionID: action.ActionID})
				continue
			}
			if p, ok := contentPart(part); ok {
				step.Content = append(step.Content, p)
			}
		}
	}

	step.StopReason, step.Error = stopReason(ev, len(step.Actions) > 0)
	step.Metrics = stepMetrics(ev.UsageMetadata)
	if ev.ModelVersion != "" {
		step.Model = &ModelMetadata{Name: ev.ModelVersion}
	}

	if len(step.Content) == 0 && step.Metrics == nil && step.Error == nil {
		return nil, results
	}
	if step.Source != "agent" {
		// A stop reason describes a model call; user and system steps have none.
		step.StopReason = ""
	}
	return step, results
}

// contentPart maps a text, reasoning or media part. Parts that carry nothing
// ATIF can represent are dropped.
func contentPart(part *genai.Part) (Part, bool) {
	switch {
	case part.Thought:
		r := &Reasoning{Text: part.Text}
		if len(part.ThoughtSignature) > 0 {
			r.Signature = base64.StdEncoding.EncodeToString(part.ThoughtSignature)
		}
		if r.Text == "" && r.Signature == "" {
			return Part{}, false
		}
		return Part{Reasoning: r}, true
	case part.Text != "":
		return Part{Text: new(part.Text)}, true
	case part.InlineData != nil && len(part.InlineData.Data) > 0:
		sum := sha256.Sum256(part.InlineData.Data)
		return Part{Source: &MediaSource{
			MediaType: mediaType(part.InlineData.MIMEType),
			Digest:    "urn:sha256:" + hex.EncodeToString(sum[:]),
			SizeBytes: new(int64(len(part.InlineData.Data))),
			Filename:  part.InlineData.DisplayName,
		}}, true
	case part.FileData != nil && part.FileData.FileURI != "":
		return Part{Source: &MediaSource{
			MediaType: mediaType(part.FileData.MIMEType),
			URI:       part.FileData.FileURI,
			Filename:  part.FileData.DisplayName,
		}}, true
	}
	return Part{}, false
}

func mediaType(mime string) string {
	if mime == "" {
		return "application/octet-stream"
	}
	return mime
}

// partType derives the type discriminator a trajectories document requires.
func partType(p Part) string {
	switch {
	case p.ActionID != "":
		return "action"
	case p.Reasoning != nil:
		return "reasoning"
	case p.Data != nil:
		return "data"
	case p.Source != nil:
		switch major, _, _ := strings.Cut(p.Source.MediaType, "/"); major {
		case "image", "audio", "video":
			return major
		}
		return "document"
	}
	return "text"
}

func callAction(id string, call *genai.FunctionCall) Action {
	return Action{
		ActionID:  id,
		Type:      "tool",
		Name:      call.Name,
		Arguments: call.Args,
		Canonical: canonicalCall(call.Name, call.Args),
	}
}

// resultAction builds the action update a tool result contributes. The
// response map is kept whole as a data part: it is the tool's structured
// output, and flattening it to text would lose the fields evaluators key on.
func resultAction(id string, resp *genai.FunctionResponse) Action {
	a := Action{ActionID: id, Canonical: canonicalResult(resp.Name, resp.Response)}
	if len(resp.Response) > 0 {
		a.Output = []Part{{Data: resp.Response}}
	}
	if msg, failed := toolError(resp.Response); failed {
		a.Errored = new(true)
		a.Error = &ErrorInfo{Message: msg}
	}
	return a
}

// toolError reports whether a tool response is a failure. ADK reports a tool
// error as a response whose "error" key holds the message.
func toolError(resp map[string]any) (string, bool) {
	v, ok := resp["error"]
	if !ok || v == nil {
		return "", false
	}
	msg, isString := v.(string)
	if !isString {
		msg = fmt.Sprint(v)
	}
	if msg == "" {
		return "", false
	}
	return msg, true
}

// stopReason maps how a model call ended. A call that requested tools stops
// for "tools" whatever the provider's finish reason says: providers disagree
// on whether a tool call is a STOP.
func stopReason(ev *session.Event, hasCalls bool) (string, *ErrorInfo) {
	if ev.ErrorCode != "" || ev.ErrorMessage != "" {
		return stopErrored, &ErrorInfo{Code: ev.ErrorCode, Message: ev.ErrorMessage}
	}
	if ev.Interrupted {
		return stopCancelled, nil
	}
	if hasCalls {
		return stopTools, nil
	}
	switch ev.FinishReason {
	case "":
		return "", nil
	case genai.FinishReasonStop:
		return stopCompleted, nil
	case genai.FinishReasonMaxTokens:
		return stopMaxTokens, nil
	case genai.FinishReasonSafety, genai.FinishReasonRecitation, genai.FinishReasonBlocklist,
		genai.FinishReasonProhibitedContent, genai.FinishReasonSPII, genai.FinishReasonImageSafety:
		return stopRefused, nil
	}
	return strings.ToLower(string(ev.FinishReason)), nil
}

// stepMetrics maps provider usage onto ATIF's inclusive token counts.
//
// PromptTokenCount already includes cache reads on every provider adapter, so
// it maps straight to input_tokens. CandidatesTokenCount excludes thinking
// tokens in the genai type, and ATIF's output_tokens includes them, so the two
// are added; adapters that fold reasoning into the candidate count leave
// ThoughtsTokenCount zero and are unaffected.
func stepMetrics(u *genai.GenerateContentResponseUsageMetadata) *StepMetrics {
	if u == nil {
		return nil
	}
	if u.PromptTokenCount == 0 && u.CandidatesTokenCount == 0 && u.ThoughtsTokenCount == 0 {
		return nil
	}
	input := max(int64(u.PromptTokenCount), int64(u.CachedContentTokenCount))
	m := &StepMetrics{
		InputTokens:  new(input),
		OutputTokens: new(int64(u.CandidatesTokenCount) + int64(u.ThoughtsTokenCount)),
	}
	if u.CachedContentTokenCount > 0 {
		m.CacheReadTokens = new(int64(u.CachedContentTokenCount))
	}
	if u.ThoughtsTokenCount > 0 {
		m.ReasoningTokens = new(int64(u.ThoughtsTokenCount))
	}
	return m
}

// adkExtension records the ADK event fields ATIF has no place for, under
// ADK's own namespace.
func adkExtension(ev *session.Event) map[string]any {
	data := make(map[string]any, 3)
	if ev.InvocationID != "" {
		data["invocation_id"] = ev.InvocationID
	}
	if ev.Author != "" {
		data["author"] = ev.Author
	}
	if ev.Branch != "" {
		data["branch"] = ev.Branch
	}
	if len(data) == 0 {
		return nil
	}
	return map[string]any{ExtADK: data}
}
