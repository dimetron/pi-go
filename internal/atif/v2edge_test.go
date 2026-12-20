package atif

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

const eventsMeta = `{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"events"}}`

// eventsHeader names the agent. A consolidated trajectory must have one, so
// every hand-written document starts with it.
const eventsHeader = `{"type":"event","trajectory_id":"t","event":{"event_id":"h","timestamp":"2026-12-20T10:00:00Z","trajectory":{"agent":{"name":"test-agent"}}}}`

// consolidateLines consolidates a hand-written events document, checks both
// it and the result against the schema, and returns the result's records.
func consolidateLines(t *testing.T, lines ...string) []map[string]any {
	t.Helper()
	doc := []byte(eventsMeta + "\n" + eventsHeader + "\n" + strings.Join(lines, "\n") + "\n")
	requireValidDocument(t, doc, DocumentEvents)
	var out bytes.Buffer
	if err := Consolidate(bytes.NewReader(doc), &out); err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	return requireValidDocument(t, out.Bytes(), DocumentTrajectories)
}

// event renders one event record for trajectory "t" at second sec.
func event(id string, sec int, payload string) string {
	ts := time.Date(2026, 12, 20, 10, 0, sec, 0, time.UTC).Format(time.RFC3339)
	return `{"type":"event","session_id":"s","trajectory_id":"t","event":{"event_id":"` + id + `","timestamp":"` + ts + `",` + payload + `}}`
}

func stepsOf(t *testing.T, records []map[string]any, trajectoryID string) []any {
	t.Helper()
	var steps []any
	for _, rec := range records {
		if rec["type"] == RecordStep && rec["trajectory_id"] == trajectoryID {
			steps = append(steps, rec["step"])
		}
	}
	return steps
}

func trajectoryOf(t *testing.T, records []map[string]any, trajectoryID string) map[string]any {
	t.Helper()
	for _, rec := range records {
		if rec["type"] == RecordTrajectory && rec["trajectory_id"] == trajectoryID {
			return rec["trajectory"].(map[string]any)
		}
	}
	t.Fatalf("no trajectory %q", trajectoryID)
	return nil
}

// TestConsolidate_ResultForDisplacedActionStaysOffTrunk covers a tool result
// that arrives after the session has jumped away from the step that asked for
// it: the result belongs to the displaced line, not to the trunk.
func TestConsolidate_ResultForDisplacedActionStaysOffTrunk(t *testing.T) {
	records := consolidateLines(t,
		event("e1", 1, `"step":{"source":"user","content":[{"text":"go"}]}`),
		event("e2", 2, `"step":{"source":"agent","content":[{"action_id":"a1"}],"actions":[{"action_id":"a1","name":"bash"}],"stop_reason":"tools"}`),
		event("e3", 3, `"branch":{"after_event_id":"e1","reason":"rewind"},"step":{"source":"agent","content":[{"text":"another way"}],"stop_reason":"completed"}`),
		event("e4", 4, `"action":{"action_id":"a1","output":[{"text":"late"}],"errored":true}`),
	)
	requireEqual(t, "trunk steps", len(stepsOf(t, records, "t")), 2)
	side := stepsOf(t, records, "t#rewind-1")
	requireEqual(t, "side steps", len(side), 1)
	requireEqual(t, "late result", at(t, side[0], "actions", 0, "output"), []any{map[string]any{"type": "text", "text": "late"}})
	requireEqual(t, "late result errored", at(t, side[0], "actions", 0, "errored"), true)
	requireEqual(t, "side end time", at(t, side[0], "end_time"), "2026-12-20T10:00:04Z")
	// How a line ended decides its status; one that stopped for tools has none.
	if status, ok := trajectoryOf(t, records, "t#rewind-1")["status"]; ok {
		t.Errorf("side status = %v, want none", status)
	}
}

func TestConsolidate_BranchStatusFollowsLastStep(t *testing.T) {
	for stop, want := range map[string]string{"errored": "failed", "completed": "completed"} {
		records := consolidateLines(t,
			event("e1", 1, `"step":{"source":"user","content":[{"text":"go"}]}`),
			event("e2", 2, `"response_id":"r1","step":{"source":"agent","content":[{"text":"x"}],"stop_reason":"`+stop+`"}`),
			event("e3", 3, `"branch":{"after_event_id":"e1"},"response_id":"r2","step":{"source":"agent","content":[{"text":"y"}],"stop_reason":"completed"}`),
		)
		// One replaced agent step with no stated reason is a retry.
		requireEqual(t, stop+" status", trajectoryOf(t, records, "t#retry-1")["status"], want)
	}
}

// TestConsolidate_BranchFromRoot covers a jump with no after_event_id: the new
// line shares nothing with what came before.
func TestConsolidate_BranchFromRoot(t *testing.T) {
	records := consolidateLines(t,
		event("e1", 1, `"step":{"source":"user","content":[{"text":"first try"}]}`),
		event("e2", 2, `"step":{"source":"agent","content":[{"text":"answer"}],"stop_reason":"completed"}`),
		event("e3", 3, `"branch":{},"step":{"source":"user","content":[{"text":"start over"}]}`),
	)
	requireEqual(t, "trunk", at(t, stepsOf(t, records, "t")[0], "content", 0, "text"), "start over")
	side := trajectoryOf(t, records, "t#rewind-1")
	requireEqual(t, "side step count", side["step_count"], 2)
	requireEqual(t, "side first step", side["first_step_id"], 1)
	if _, ok := side["parent_event_id"]; ok {
		t.Errorf("a branch from the root has a parent event: %v", side)
	}
}

// TestConsolidate_UnknownBranchTargetChainsLinearly covers a branch naming an
// event that is not in the document.
func TestConsolidate_UnknownBranchTargetChainsLinearly(t *testing.T) {
	records := consolidateLines(t,
		event("e1", 1, `"step":{"source":"user","content":[{"text":"one"}]}`),
		event("e2", 2, `"branch":{"after_event_id":"nope"},"step":{"source":"user","content":[{"text":"two"}]}`),
	)
	requireEqual(t, "steps", len(stepsOf(t, records, "t")), 2)
	requireEqual(t, "trajectories", len(records), 5) // meta, session, trajectory, 2 steps
}

// TestConsolidate_FoldingRules covers the turn machine's less common paths:
// slices coalescing while a response is still being generated, late metrics,
// a standalone action declaration, and a repeated event.
func TestConsolidate_FoldingRules(t *testing.T) {
	records := consolidateLines(t,
		event("e1", 1, `"step":{"source":"user","content":[{"text":"go"}]}`),
		// No response_id and no stop reason yet: the next slice is the same response.
		event("e2", 2, `"step":{"source":"agent","content":[{"reasoning":{"text":"thinking"}}]}`),
		event("e3", 3, `"step":{"source":"agent","content":[{"text":"answer"}]}`),
		// Late usage for that response.
		event("e4", 4, `"step":{"source":"agent","stop_reason":"completed","metrics":{"input_tokens":10,"output_tokens":2,"cost_usd":0.5,"cost_source":"reported"}}`),
		// The same event delivered twice is counted once.
		event("e4", 4, `"step":{"source":"agent","stop_reason":"completed","metrics":{"input_tokens":999,"output_tokens":999}}`),
		// An action declared on its own opens a step for it.
		event("e5", 5, `"action":{"action_id":"a1","name":"mcp__docs__search","canonical":{"mcp":{"server_name":"docs","tool_name":"search"}}}`),
		event("e6", 6, `"action":{"action_id":"a1","error":{"message":"boom"},"end_time":"2026-12-20T10:00:09Z"}`),
	)
	steps := stepsOf(t, records, "t")
	if len(steps) != 3 {
		t.Fatalf("got %d steps, want user, one folded response and the action step", len(steps))
	}
	requireEqual(t, "folded content", at(t, steps[1], "content"), []any{
		map[string]any{"type": "reasoning", "reasoning": map[string]any{"text": "thinking"}},
		map[string]any{"type": "text", "text": "answer"},
	})
	requireEqual(t, "folded events", at(t, steps[1], "event_ids"), []any{"e2", "e3", "e4"})
	requireEqual(t, "late metrics", at(t, steps[1], "metrics", "input_tokens"), 10)
	requireEqual(t, "late stop reason", at(t, steps[1], "stop_reason"), "completed")

	action := at(t, steps[2], "actions", 0)
	requireEqual(t, "mcp-only overlay type", at(t, action, "canonical", "type"), "mcp_tool")
	// An error makes the action errored even when the writer did not say so.
	requireEqual(t, "errored", at(t, action, "errored"), true)
	requireEqual(t, "action end time", at(t, action, "end_time"), "2026-12-20T10:00:09Z")
	requireEqual(t, "synthesized content", at(t, steps[2], "content"), []any{map[string]any{"type": "action", "action_id": "a1"}})

	// Every model call that reported usage had a cost, so the total is given.
	final := trajectoryOf(t, records, "t")["final_metrics"]
	if _, ok := final.(map[string]any)["total_cost_usd"]; ok {
		t.Errorf("total cost given although the action step reported none: %v", final)
	}
}

// TestConsolidate_LateMetricsWithNoAgentStep covers late usage arriving before
// any model response: there is nothing to attach it to.
func TestConsolidate_LateMetricsWithNoAgentStep(t *testing.T) {
	records := consolidateLines(t,
		event("e1", 1, `"step":{"source":"user","content":[{"text":"go"}]}`),
		event("e2", 2, `"step":{"source":"agent","stop_reason":"completed"}`),
	)
	requireEqual(t, "steps", len(stepsOf(t, records, "t")), 1)
}

func TestConsolidate_TotalCostNeedsEveryCall(t *testing.T) {
	priced := `"metrics":{"input_tokens":10,"output_tokens":2,"cost_usd":0.25,"cost_source":"reported"}`
	records := consolidateLines(t,
		event("e1", 1, `"response_id":"r1","step":{"source":"agent","content":[{"text":"a"}],"stop_reason":"completed",`+priced+`}`),
		event("e2", 2, `"response_id":"r2","step":{"source":"agent","content":[{"text":"b"}],"stop_reason":"completed",`+priced+`}`),
	)
	final := trajectoryOf(t, records, "t")["final_metrics"]
	requireEqual(t, "total cost", at(t, final, "total_cost_usd"), 0.5)
	requireEqual(t, "cost source", at(t, final, "cost_source"), "reported")
}

// TestConsolidate_SkipsWhatItCannotRead covers the reader rules: an
// unparseable line and records it has no use for are skipped, not fatal.
func TestConsolidate_SkipsWhatItCannotRead(t *testing.T) {
	doc := strings.Join([]string{
		eventsMeta,
		eventsHeader,
		`{"type":"event","trajectory_id":"t","event":{"event_id":"e1","timestamp":"2026-12-20T10:00:01Z","step":{"source":"user","content":[{"text":"kept"}]}}}`,
		`{"type":"event","trajectory_id":"t","event":{"event_id":"e2","timesta`,                                  // torn
		`{"type":"event","event":{"event_id":"e3","timestamp":"2026-12-20T10:00:03Z","step":{"source":"user"}}}`, // no trajectory
		`{"type":"something_new","trajectory_id":"t"}`,
		``,
	}, "\n")
	var out bytes.Buffer
	if err := Consolidate(strings.NewReader(doc), &out); err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	records := requireValidDocument(t, out.Bytes(), DocumentTrajectories)
	// No session_id on the event, so there is no session row.
	requireEqual(t, "records", len(records), 3)
	requireEqual(t, "kept step", at(t, records[2], "step", "content", 0, "text"), "kept")
}

type failingWriter struct{ after int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.after <= 0 {
		return 0, os.ErrClosed
	}
	w.after--
	return len(p), nil
}

func TestConsolidate_ReportsWriteFailure(t *testing.T) {
	doc := eventsMeta + "\n" + eventsHeader + "\n" +
		event("e1", 1, `"step":{"source":"user","content":[{"text":"go"}]}`) + "\n" +
		`{"type":"extension","trajectory_id":"t","extension":{"namespace":"com.example","data":{"k":1}}}` + "\n"
	// Fail on the first record, then on the passed-through extension record.
	for _, after := range []int{0, 4} {
		if err := Consolidate(strings.NewReader(doc), &failingWriter{after: after}); err == nil {
			t.Errorf("Consolidate reported no error with the writer failing after %d writes", after)
		}
	}
}

func TestEventWriter_MediaPartsAndFileReferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	ev := v2Event("e1", "user", 0,
		&genai.Part{InlineData: &genai.Blob{MIMEType: "audio/wav", Data: []byte{1}}},
		&genai.Part{InlineData: &genai.Blob{MIMEType: "video/mp4", Data: []byte{2}}},
		&genai.Part{InlineData: &genai.Blob{Data: []byte{3}, DisplayName: "blob.bin"}},
		&genai.Part{FileData: &genai.FileData{FileURI: "gs://bucket/report.pdf", MIMEType: "application/pdf", DisplayName: "report.pdf"}},
		// Parts with nothing ATIF can represent are dropped.
		&genai.Part{Thought: true},
		&genai.Part{},
		nil,
	)
	if err := w.AppendEvent(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	requireValidDocument(t, data, DocumentEvents)

	var out bytes.Buffer
	if err := Consolidate(bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	records := requireValidDocument(t, out.Bytes(), DocumentTrajectories)
	content := at(t, records[3], "step", "content").([]any)
	var types []any
	for _, part := range content {
		types = append(types, part.(map[string]any)["type"])
	}
	requireEqual(t, "part types", types, []any{"audio", "video", "document", "document"})
	requireEqual(t, "default media type", at(t, content[2], "source", "media_type"), "application/octet-stream")
	requireEqual(t, "file reference", at(t, content[3], "source"), map[string]any{
		"media_type": "application/pdf", "uri": "gs://bucket/report.pdf", "filename": "report.pdf",
	})
}

func TestEventWriter_SkipsEventsWithNothingToRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	ctx := context.Background()
	for _, ev := range []*session.Event{nil, {ID: "empty"}, v2Event("blank", "pi", 0, &genai.Part{})} {
		if err := w.AppendEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if w.Exists() {
		t.Fatal("events with no content created a document")
	}
	if err := w.Backfill([]*session.Event{{ID: "empty"}}); err != nil || w.Exists() {
		t.Fatalf("backfilling nothing wrote a document (err %v)", err)
	}

	// An errored model call has no content but is recorded with its error.
	failed := &session.Event{ID: "boom", Author: "pi", Timestamp: v2Start}
	failed.ErrorCode, failed.ErrorMessage = "429", "quota exceeded"
	if err := w.AppendEvent(ctx, failed); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	records := requireValidDocument(t, data, DocumentEvents)
	step := at(t, records[2], "event", "step")
	requireEqual(t, "errored step error", at(t, step, "error"), map[string]any{"code": "429", "message": "quota exceeded"})
	requireEqual(t, "errored step stop reason", at(t, step, "stop_reason"), "errored")
}

func TestEventWriter_ProviderAndVersionPatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, SessionMeta{SessionID: "s", AgentName: "pi-go", Model: "m"})
	if err := w.AppendEvent(context.Background(), v2Event("e1", "user", 0, &genai.Part{Text: "hi"})); err != nil {
		t.Fatal(err)
	}
	if err := w.SetProvider("anthropic"); err != nil {
		t.Fatal(err)
	}
	if err := w.SetVersion("1.5.0"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	records := requireValidDocument(t, data, DocumentEvents)
	last := at(t, records[len(records)-1], "event", "trajectory", "agent")
	requireEqual(t, "patched agent", last, map[string]any{
		"name": "pi-go", "version": "1.5.0", "model": map[string]any{"name": "m", "provider": "anthropic"},
	})
}

// TestEventWriter_ReportsUnwritablePath covers the document's directory being
// gone: every operation reports it rather than losing events silently.
func TestEventWriter_ReportsUnwritablePath(t *testing.T) {
	// A path below a regular file can be neither read nor created.
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, EventsFileName)
	ev := v2Event("e1", "user", 0, &genai.Part{Text: "hi"})

	if err := NewEventWriter(path, sampleMeta()).AppendEvent(context.Background(), ev); err == nil {
		t.Error("AppendEvent reported no error")
	}
	if err := NewEventWriter(path, sampleMeta()).Backfill([]*session.Event{ev}); err == nil {
		t.Error("Backfill reported no error")
	}
	if err := NewEventWriter(path, sampleMeta()).AppendCompaction(v2Start, CompactionInfo{Trigger: "manual"}); err == nil {
		t.Error("AppendCompaction reported no error")
	}
	// SetModel is not checked here: with nothing recorded yet it has nothing
	// to write, and whether reading the path reports "not found" (Windows) or
	// "not a directory" (Unix) decides whether it notices at all.
}

func TestEventWriter_UnencodableResultIsDroppedNotFatal(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	ctx := context.Background()
	bad := v2Event("e1", "pi", 0, &genai.Part{FunctionResponse: &genai.FunctionResponse{
		ID: "c1", Name: "bash", Response: map[string]any{"ch": make(chan int)},
	}})
	if err := w.AppendEvent(ctx, bad); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendEvent(ctx, v2Event("e2", "user", time.Second, &genai.Part{Text: "still recording"})); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	records := requireValidDocument(t, data, DocumentEvents)
	requireEqual(t, "last record", at(t, records[len(records)-1], "event", "step", "content", 0, "text"), "still recording")
}

func TestConverterHelpers(t *testing.T) {
	// Counts may arrive as any of the number types a decoded or in-process map holds.
	for _, v := range []any{float64(7), 7, int32(7), int64(7)} {
		if got, ok := integer(map[string]any{"n": v}, "n"); !ok || got != 7 {
			t.Errorf("integer(%T) = %d, %v", v, got, ok)
		}
	}
	for _, v := range []any{7.5, "7", nil} {
		if _, ok := integer(map[string]any{"n": v}, "n"); ok {
			t.Errorf("integer(%v) accepted a non-integer", v)
		}
	}

	// A tool error is a non-empty "error"; anything else is a normal result.
	for _, tt := range []struct {
		resp   map[string]any
		want   string
		failed bool
	}{
		{map[string]any{"error": "boom"}, "boom", true},
		{map[string]any{"error": map[string]any{"code": 3}}, "map[code:3]", true},
		{map[string]any{"error": ""}, "", false},
		{map[string]any{"error": nil}, "", false},
		{map[string]any{"stdout": "ok"}, "", false},
	} {
		if got, failed := toolError(tt.resp); got != tt.want || failed != tt.failed {
			t.Errorf("toolError(%v) = %q, %v", tt.resp, got, failed)
		}
	}

	if got := formatTime(time.Time{}); got != "" {
		t.Errorf("formatTime(zero) = %q, want empty so the field is omitted", got)
	}
	if got, _ := stopReason(&session.Event{LLMResponse: v2Event("x", "pi", 0).LLMResponse}, false); got != "" {
		t.Errorf("stopReason with no finish reason = %q", got)
	}
	ev := &session.Event{}
	ev.FinishReason = genai.FinishReason("MALFORMED_FUNCTION_CALL")
	if got, _ := stopReason(ev, false); got != "malformed_function_call" {
		t.Errorf("an unmapped finish reason became %q", got)
	}
	if later("not a time", "2026-12-20T10:00:00Z") || !later("2026-12-20T10:00:00Z", "") {
		t.Error("later mishandles an unparseable or empty timestamp")
	}
}

func TestCanonicalEdgeCases(t *testing.T) {
	for _, tt := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"read", map[string]any{}, `null`},
		{"read", map[string]any{"file_path": "a", "offset": float64(5)}, `{"file_read":{"line_start":5,"path":"a"}}`},
		{"read", map[string]any{"file_path": "a", "limit": float64(3)}, `{"file_read":{"line_end":3,"line_start":1,"path":"a"}}`},
		{"edit", map[string]any{}, `null`},
		{"grep", map[string]any{}, `null`},
		{"web_search", map[string]any{}, `null`},
		{"subagent", map[string]any{}, `null`},
		{"subagent", map[string]any{"chain": []any{map[string]any{"agent": "a", "task": "t"}, "junk"}}, `{"multi":{"actions":[{"subagent":{"agent_name":"a","prompt":"t"}}]}}`},
		{"subagent", map[string]any{"tasks": []any{"junk"}, "agent": "solo"}, `{"subagent":{"agent_name":"solo"}}`},
	} {
		got, _ := json.Marshal(canonicalCall(tt.tool, tt.args))
		if string(got) != tt.want {
			t.Errorf("canonicalCall(%q, %v) = %s, want %s", tt.tool, tt.args, got, tt.want)
		}
	}
	for _, tt := range []struct {
		tool string
		resp map[string]any
		want string
	}{
		{"bash", map[string]any{"stdout": "x"}, `null`},
		{"read", map[string]any{"content": "x"}, `null`},
		{"subagent", map[string]any{"results": []any{}}, `null`},
		{"subagent", map[string]any{"results": []any{map[string]any{"agent": "a"}}}, `null`},
		{"subagent", map[string]any{"results": []any{map[string]any{"session_id": "c1"}}}, `{"subagent":{"trajectory_id":"c1"}}`},
	} {
		got, _ := json.Marshal(canonicalResult(tt.tool, tt.resp))
		if string(got) != tt.want {
			t.Errorf("canonicalResult(%q, %v) = %s, want %s", tt.tool, tt.resp, got, tt.want)
		}
	}

	// A result's overlay replaces what it cannot merge into.
	merged := mergeCanonical(map[string]any{"multi": map[string]any{"actions": []any{1, 2}}}, map[string]any{"multi": map[string]any{"actions": []any{3}}})
	got, _ := json.Marshal(merged)
	if string(got) != `{"multi":{"actions":[3]}}` {
		t.Errorf("mergeCanonical of unequal lists = %s", got)
	}
	if got := mergeCanonical(nil, map[string]any{"a": 1}); got["a"] != 1 {
		t.Errorf("mergeCanonical into nil = %v", got)
	}
}

func TestWriterV1_NoUsageMeansNoMetrics(t *testing.T) {
	if metricsV1(nil) != nil || metricsV1(&genai.GenerateContentResponseUsageMetadata{}) != nil {
		t.Error("metricsV1 reported metrics for a response with no usage")
	}
	if stepMetrics(nil) != nil || stepMetrics(&genai.GenerateContentResponseUsageMetadata{}) != nil {
		t.Error("stepMetrics reported metrics for a response with no usage")
	}
}
