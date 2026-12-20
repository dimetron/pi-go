package atif

// ATIF v2.0 record types.
//
// v2.0 is NDJSON: line 1 is a "meta" record and every later line is one
// record. pi-go writes the "events" document type (an append-only stream, one
// line per thing that happened) while a session runs, and Consolidate folds
// that stream into the "trajectories" document type that evaluators read.
//
// Field names follow spec/v2.0/schema/atif.proto in
// github.com/harbor-framework/atif. Optional fields are omitted when unknown
// rather than written as zero values, as the spec asks of writers; that is why
// counts that may legitimately be zero are pointers.

// SchemaVersionV2 is the schema_version this package writes in v2 documents.
const SchemaVersionV2 = "ATIF-v2.0"

// Document types carried in the meta record.
const (
	DocumentEvents       = "events"
	DocumentTrajectories = "trajectories"
)

// Record type discriminators.
const (
	RecordMeta       = "meta"
	RecordEvent      = "event"
	RecordSession    = "session"
	RecordTrajectory = "trajectory"
	RecordStep       = "step"
	RecordExtension  = "extension"
)

// Extension namespaces pi-go writes under.
const (
	// ExtADK holds the ADK event fields that have no ATIF equivalent.
	ExtADK = "com.google.adk"
	// ExtPiGo holds pi-go's own fields.
	ExtPiGo = "io.github.dimetron.pi-go"
	// ExtOTel holds the OpenTelemetry trace context an event was produced
	// under, so a trajectory can be joined to its live trace.
	ExtOTel = "io.opentelemetry"
)

// Record is one NDJSON line. Exactly one payload field matches Type.
type Record struct {
	Type         string `json:"type"`
	SessionID    string `json:"session_id,omitempty"`
	TrajectoryID string `json:"trajectory_id,omitempty"`

	Meta       *DocumentMeta     `json:"meta,omitempty"`
	Event      *TrajectoryEvent  `json:"event,omitempty"`
	Session    *SessionInfo      `json:"session,omitempty"`
	Trajectory *TrajectoryInfo   `json:"trajectory,omitempty"`
	Step       *StepV2           `json:"step,omitempty"`
	Extension  *ExtensionPayload `json:"extension,omitempty"`
}

// DocumentMeta is the payload of the first line of every v2 document.
type DocumentMeta struct {
	SchemaVersion string `json:"schema_version"`
	DocumentType  string `json:"document_type"`
	CreateTime    string `json:"create_time,omitempty"`
	// Manifest indexes a trajectories document; an events document has none.
	Manifest   *DocumentManifest `json:"manifest,omitempty"`
	Extensions map[string]any    `json:"extensions,omitempty"`
}

// ExtensionPayload is the payload of a standalone extension record.
type ExtensionPayload struct {
	Namespace string         `json:"namespace"`
	Data      map[string]any `json:"data,omitempty"`
}

// ErrorInfo describes a failure on a trajectory, step or action.
type ErrorInfo struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// EventBranch marks an event that does not continue from the previous one.
// AfterEventID is the last event kept on the trunk; nil branches from before
// every event.
type EventBranch struct {
	AfterEventID *string `json:"after_event_id,omitempty"`
	Reason       string  `json:"reason,omitempty"`
}

// TrajectoryEvent is the payload of an "event" record. At most one of
// Trajectory, Step and Action is set.
type TrajectoryEvent struct {
	EventID    string       `json:"event_id"`
	Branch     *EventBranch `json:"branch,omitempty"`
	Seq        *int64       `json:"seq,omitempty"`
	Timestamp  string       `json:"timestamp,omitempty"`
	ResponseID string       `json:"response_id,omitempty"`

	Trajectory *TrajectoryInfo `json:"trajectory,omitempty"`
	Step       *StepV2         `json:"step,omitempty"`
	Action     *Action         `json:"action,omitempty"`

	Extensions map[string]any `json:"extensions,omitempty"`
}

// SessionInfo is the payload of a "session" record.
type SessionInfo struct {
	Title        string        `json:"title,omitempty"`
	StartTime    string        `json:"start_time,omitempty"`
	EndTime      string        `json:"end_time,omitempty"`
	FinalMetrics *FinalMetrics `json:"final_metrics,omitempty"`
}

// TrajectoryInfo is both the trajectory patch carried by an event and the
// consolidated trajectory row. The derived fields (lineage helpers, times,
// counts, final metrics) are only set in a trajectories document.
type TrajectoryInfo struct {
	ParentTrajectoryID  string `json:"parent_trajectory_id,omitempty"`
	ParentReason        string `json:"parent_reason,omitempty"`
	ParentEventID       string `json:"parent_event_id,omitempty"`
	ParentActionID      string `json:"parent_action_id,omitempty"`
	ParentStepID        *int   `json:"parent_step_id,omitempty"`
	ParentStepsExcluded *bool  `json:"parent_steps_excluded,omitempty"`

	// AncestorTrajectoryIDs is derived; nil omits it, and a root trajectory in
	// a trajectories document carries an explicit empty list.
	AncestorTrajectoryIDs []string `json:"ancestor_trajectory_ids,omitzero"`
	ChildTrajectoryIDs    []string `json:"child_trajectory_ids,omitempty"`
	TrajectoryDepth       *int     `json:"trajectory_depth,omitempty"`

	Version string     `json:"version,omitempty"`
	Title   string     `json:"title,omitempty"`
	Status  string     `json:"status,omitempty"`
	Error   *ErrorInfo `json:"error,omitempty"`

	StartTime string `json:"start_time,omitempty"`
	EndTime   string `json:"end_time,omitempty"`

	StepCount   *int `json:"step_count,omitempty"`
	FirstStepID *int `json:"first_step_id,omitempty"`

	Agent        *AgentMetadata `json:"agent,omitempty"`
	Environments []Environment  `json:"environments,omitempty"`
	FinalMetrics *FinalMetrics  `json:"final_metrics,omitempty"`

	Extensions map[string]any `json:"extensions,omitempty"`
}

// AgentMetadata describes the agent that produced a trajectory.
type AgentMetadata struct {
	Name    string         `json:"name,omitempty"`
	Version string         `json:"version,omitempty"`
	Model   *ModelMetadata `json:"model,omitempty"`
}

// ModelMetadata names a model and the backend that served it.
type ModelMetadata struct {
	Name     string `json:"name,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// Environment describes where actions ran.
type Environment struct {
	OS   string `json:"os,omitempty"`
	Arch string `json:"arch,omitempty"`
	Cwd  string `json:"cwd,omitempty"`
}

// StepMetrics is the token and cost accounting of one model call. Input
// tokens include cache reads and cache writes; output tokens include
// reasoning tokens.
type StepMetrics struct {
	InputTokens      *int64   `json:"input_tokens,omitempty"`
	OutputTokens     *int64   `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64   `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  *int64   `json:"reasoning_tokens,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
	CostSource       string   `json:"cost_source,omitempty"`
	ResponseID       string   `json:"response_id,omitempty"`
}

// FinalMetrics is the cumulative accounting of a trajectory or session.
type FinalMetrics struct {
	TotalInputTokens      *int64   `json:"total_input_tokens,omitempty"`
	TotalOutputTokens     *int64   `json:"total_output_tokens,omitempty"`
	TotalCacheReadTokens  *int64   `json:"total_cache_read_tokens,omitempty"`
	TotalCacheWriteTokens *int64   `json:"total_cache_write_tokens,omitempty"`
	TotalReasoningTokens  *int64   `json:"total_reasoning_tokens,omitempty"`
	TotalCostUSD          *float64 `json:"total_cost_usd,omitempty"`
	CostSource            string   `json:"cost_source,omitempty"`
	TotalSteps            *int     `json:"total_steps,omitempty"`
	TotalLLMCalls         *int     `json:"total_llm_calls,omitempty"`
	TotalDurationMS       *float64 `json:"total_duration_ms,omitempty"`
}

// StepV2 is one logical turn: a user message, a system event such as a
// compaction, or one model call with the actions it requested.
type StepV2 struct {
	StepID     *int            `json:"step_id,omitempty"`
	EventIDs   []string        `json:"event_ids,omitempty"`
	Source     string          `json:"source,omitempty"`
	StartTime  string          `json:"start_time,omitempty"`
	EndTime    string          `json:"end_time,omitempty"`
	Model      *ModelMetadata  `json:"model,omitempty"`
	Compaction *CompactionInfo `json:"compaction,omitempty"`
	Content    []Part          `json:"content,omitempty"`
	Actions    []Action        `json:"actions,omitempty"`
	Error      *ErrorInfo      `json:"error,omitempty"`
	StopReason string          `json:"stop_reason,omitempty"`
	Metrics    *StepMetrics    `json:"metrics,omitempty"`
	Extensions map[string]any  `json:"extensions,omitempty"`
}

// Part is one content part. Exactly one of Text, Reasoning, Data, Source and
// ActionID is set. Type is derived: it is omitted in an events document and
// required in a trajectories document.
type Part struct {
	Type      string         `json:"type,omitempty"`
	Text      *string        `json:"text,omitempty"`
	Reasoning *Reasoning     `json:"reasoning,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
	Source    *MediaSource   `json:"source,omitempty"`
	ActionID  string         `json:"action_id,omitempty"`
}

// Reasoning is a model's reasoning. Text may be empty when the provider
// redacted it and returned only a signature.
type Reasoning struct {
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`
}

// MediaSource references image, audio, video or document bytes. pi-go records
// the digest and size of inline media rather than the bytes themselves.
type MediaSource struct {
	MediaType string `json:"media_type,omitempty"`
	URI       string `json:"uri,omitempty"`
	Digest    string `json:"digest,omitempty"`
	SizeBytes *int64 `json:"size_bytes,omitempty"`
	Filename  string `json:"filename,omitempty"`
}

// CompactionInfo marks a step at which the context window was rewritten.
type CompactionInfo struct {
	Trigger      string `json:"trigger,omitempty"`
	Boundary     string `json:"boundary,omitempty"`
	EventIDStart string `json:"event_id_start,omitempty"`
	EventIDEnd   string `json:"event_id_end,omitempty"`
	StepIDStart  *int   `json:"step_id_start,omitempty"`
	StepIDEnd    *int   `json:"step_id_end,omitempty"`
	Summary      string `json:"summary,omitempty"`
	TokensBefore *int64 `json:"tokens_before,omitempty"`
	TokensAfter  *int64 `json:"tokens_after,omitempty"`
}

// Action is a tool call together with its result. In an events document the
// call arrives on a step event and the result on a later action event with
// the same ActionID; Consolidate merges the two.
type Action struct {
	ActionID  string         `json:"action_id"`
	EventIDs  []string       `json:"event_ids,omitempty"`
	Type      string         `json:"type,omitempty"`
	Executor  string         `json:"executor,omitempty"`
	Errored   *bool          `json:"errored,omitempty"`
	Error     *ErrorInfo     `json:"error,omitempty"`
	Name      string         `json:"name,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Output    []Part         `json:"output,omitempty"`
	// Canonical is the harness-agnostic view of the action: a map with one
	// key naming the canonical kind ("shell_command", "file_read", ...) whose
	// value holds that kind's fields. Consolidate adds the derived "type" key.
	Canonical map[string]any `json:"canonical,omitempty"`
	StartTime string         `json:"start_time,omitempty"`
	EndTime   string         `json:"end_time,omitempty"`
}
