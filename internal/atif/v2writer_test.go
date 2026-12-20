package atif

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

var v2Start = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// v2Event builds a session event the way the runner persists one.
func v2Event(id, author string, offset time.Duration, parts ...*genai.Part) *session.Event {
	ev := &session.Event{ID: id, Author: author, Timestamp: v2Start.Add(offset)}
	role := genai.RoleModel
	if author == "user" {
		role = genai.RoleUser
	}
	ev.Content = &genai.Content{Role: role, Parts: parts}
	return ev
}

// toolResponse marshals a tool's result the way ADK stores it: a JSON object.
func toolResponse(t *testing.T, v any) map[string]any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// sampleSession is a turn that exercises every mapping: a user message, a
// model response with reasoning, text and two tool calls, their results (one
// failed), and a final answer.
func sampleSession(t *testing.T) []*session.Event {
	t.Helper()
	call := v2Event("e2", "pi", 2*time.Second,
		&genai.Part{Text: "The tests live in auth.", Thought: true, ThoughtSignature: []byte("sig")},
		&genai.Part{Text: "Running the tests."},
		&genai.Part{FunctionCall: &genai.FunctionCall{ID: "call_1", Name: "bash", Args: map[string]any{"command": "go test ./auth", "timeout": float64(60)}}},
		&genai.Part{FunctionCall: &genai.FunctionCall{ID: "call_2", Name: "edit", Args: map[string]any{"file_path": "auth.go", "old_string": "a", "new_string": "b"}}},
	)
	call.FinishReason = genai.FinishReasonStop
	call.ModelVersion = "claude-sonnet-4-5"
	call.InvocationID = "inv-1"
	call.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount: 1200, CandidatesTokenCount: 45, CachedContentTokenCount: 1000, ThoughtsTokenCount: 10,
	}

	results := v2Event("e3", "pi", 4*time.Second,
		&genai.Part{FunctionResponse: &genai.FunctionResponse{ID: "call_1", Name: "bash", Response: toolResponse(t, struct {
			Stdout   string `json:"stdout"`
			Stderr   string `json:"stderr"`
			ExitCode int    `json:"exit_code"`
		}{Stdout: "ok"})}},
		&genai.Part{FunctionResponse: &genai.FunctionResponse{ID: "call_2", Name: "edit", Response: map[string]any{"error": "old_string not found in file"}}},
	)
	results.Content.Role = genai.RoleUser

	final := v2Event("e4", "pi", 6*time.Second, &genai.Part{Text: "The tests pass."})
	final.FinishReason = genai.FinishReasonStop
	final.TurnComplete = true
	final.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 1300, CandidatesTokenCount: 20}

	return []*session.Event{
		v2Event("e1", "user", time.Second, &genai.Part{Text: "Run the auth tests."}),
		call, results, final,
	}
}

func sampleMeta() SessionMeta {
	return SessionMeta{
		SessionID: "sess-1", AgentName: "pi-go", Version: "1.4.2+a1b2c3d",
		Model: "claude-sonnet-4-5", Provider: "anthropic",
		WorkDir: "/work", OS: "darwin", Arch: "arm64",
	}
}

// writeSample writes the sample session through an EventWriter and returns
// the path and bytes of the events document.
func writeSample(t *testing.T) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	for _, ev := range sampleSession(t) {
		if err := w.AppendEvent(context.Background(), ev); err != nil {
			t.Fatalf("AppendEvent(%s): %v", ev.ID, err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, data
}

// at walks a decoded JSON value by map keys and list indexes.
func at(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, key := range path {
		switch k := key.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("at %v: %T is not an object", path, v)
			}
			v = m[k]
		case int:
			l, ok := v.([]any)
			if !ok || k >= len(l) {
				t.Fatalf("at %v: no index %d in %v", path, k, v)
			}
			v = l[k]
		}
	}
	return v
}

func requireEqual(t *testing.T, what string, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Errorf("%s = %s, want %s", what, g, w)
	}
}

func TestEventWriter_WritesValidEventsDocument(t *testing.T) {
	_, data := writeSample(t)
	records := requireValidDocument(t, data, DocumentEvents)

	// meta, trajectory header, user step, agent step, two results, final step.
	if len(records) != 7 {
		t.Fatalf("got %d records, want 7\n%s", len(records), data)
	}

	header := at(t, records[1], "event", "trajectory")
	requireEqual(t, "header agent", at(t, header, "agent"), map[string]any{
		"name": "pi-go", "version": "1.4.2+a1b2c3d",
		"model": map[string]any{"name": "claude-sonnet-4-5", "provider": "anthropic"},
	})
	requireEqual(t, "header environments", at(t, header, "environments"), []any{
		map[string]any{"os": "darwin", "arch": "arm64", "cwd": "/work"},
	})

	step := at(t, records[3], "event", "step")
	requireEqual(t, "agent step content", at(t, step, "content"), []any{
		map[string]any{"reasoning": map[string]any{"text": "The tests live in auth.", "signature": "c2ln"}},
		map[string]any{"text": "Running the tests."},
		map[string]any{"action_id": "call_1"},
		map[string]any{"action_id": "call_2"},
	})
	// A call that requests tools stops for tools even when the provider says STOP.
	requireEqual(t, "stop reason", at(t, step, "stop_reason"), "tools")
	// Input includes the cache read; output includes the reasoning tokens.
	requireEqual(t, "metrics", at(t, step, "metrics"), map[string]any{
		"input_tokens": 1200, "output_tokens": 55, "cache_read_tokens": 1000, "reasoning_tokens": 10,
	})
	requireEqual(t, "shell overlay", at(t, step, "actions", 0, "canonical"), map[string]any{
		"shell_command": map[string]any{"command": "go test ./auth", "timeout_sec": 60},
	})
	requireEqual(t, "edit overlay", at(t, step, "actions", 1, "canonical"), map[string]any{
		"file_write": map[string]any{"path": "auth.go", "operation": "edit"},
	})
	requireEqual(t, "adk extension", at(t, step, "extensions", ExtADK), map[string]any{
		"invocation_id": "inv-1", "author": "pi",
	})

	ok := at(t, records[4], "event", "action")
	requireEqual(t, "result exit code", at(t, ok, "canonical"), map[string]any{
		"shell_command": map[string]any{"exit_code": 0},
	})
	if at(t, ok, "errored") != nil {
		t.Errorf("a successful result is marked errored: %v", ok)
	}
	failed := at(t, records[5], "event", "action")
	requireEqual(t, "failed result", at(t, failed, "errored"), true)
	requireEqual(t, "failed result error", at(t, failed, "error"), map[string]any{"message": "old_string not found in file"})

	seen := map[string]bool{}
	for i, rec := range records[1:] {
		id := at(t, rec, "event", "event_id").(string)
		if seen[id] {
			t.Errorf("event_id %q is used twice", id)
		}
		seen[id] = true
		requireEqual(t, "seq", at(t, rec, "event", "seq"), i+1)
	}
}

// TestEventWriter_ConsolidatesToValidTrajectory is the end-to-end check: what
// the writer appends must fold into a valid trajectories document with the
// results merged into their actions.
func TestEventWriter_ConsolidatesToValidTrajectory(t *testing.T) {
	_, data := writeSample(t)
	var out bytes.Buffer
	if err := Consolidate(bytes.NewReader(data), &out); err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	records := requireValidDocument(t, out.Bytes(), DocumentTrajectories)

	// meta, session, trajectory, three steps.
	if len(records) != 6 {
		t.Fatalf("got %d records, want 6\n%s", len(records), out.String())
	}
	traj := at(t, records[2], "trajectory")
	requireEqual(t, "final metrics", at(t, traj, "final_metrics"), map[string]any{
		"total_input_tokens": 2500, "total_output_tokens": 75, "total_cache_read_tokens": 1000,
		"total_reasoning_tokens": 10, "total_steps": 3, "total_llm_calls": 2, "total_duration_ms": 5000,
	})
	requireEqual(t, "step count", at(t, traj, "step_count"), 3)

	step := at(t, records[4], "step")
	requireEqual(t, "step id", at(t, step, "step_id"), 2)
	requireEqual(t, "step end time", at(t, step, "end_time"), "2026-12-20T10:00:04Z")
	bash := at(t, step, "actions", 0)
	requireEqual(t, "merged overlay", at(t, bash, "canonical"), map[string]any{
		"type":          "shell_command",
		"shell_command": map[string]any{"command": "go test ./auth", "timeout_sec": 60, "exit_code": 0},
	})
	requireEqual(t, "merged output", at(t, bash, "output"), []any{
		map[string]any{"type": "data", "data": map[string]any{"stdout": "ok", "stderr": "", "exit_code": 0}},
	})
	requireEqual(t, "action events", at(t, bash, "event_ids"), []any{"e2", "e3"})
	requireEqual(t, "failed action", at(t, step, "actions", 1, "errored"), true)
	requireEqual(t, "step extensions survive", at(t, step, "extensions", ExtADK, "invocation_id"), "inv-1")
}

// TestEventWriter_AppendCostIsIndependentOfLength is the reason the v2 writer
// exists: recording an event must cost the size of that event, not of the
// session so far.
func TestEventWriter_AppendCostIsIndependentOfLength(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	size := func() int64 {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	appendOne := func(i int) int64 {
		ev := v2Event("", "user", time.Duration(i)*time.Second, &genai.Part{Text: "same message"})
		if err := w.AppendEvent(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		return size()
	}
	prev := appendOne(0)
	var first, last int64
	for i := 1; i <= 500; i++ {
		now := appendOne(i)
		// Compare lines with event numbers of the same width.
		switch i {
		case 100:
			first = now - prev
		case 500:
			last = now - prev
		}
		prev = now
	}
	if first == 0 || last != first {
		t.Errorf("event 100 added %d bytes and event 500 added %d; appends must not grow with the document", first, last)
	}
}

func TestEventWriter_ResumeContinuesTheDocument(t *testing.T) {
	path, before := writeSample(t)

	// A new process: a fresh writer over the same file.
	w := NewEventWriter(path, sampleMeta())
	if !w.Exists() {
		t.Fatal("Exists() = false for a written document")
	}
	if err := w.Backfill(sampleSession(t)); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendEvent(context.Background(), v2Event("e5", "user", 8*time.Second, &genai.Part{Text: "Thanks."})); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after, before) {
		t.Fatal("resuming rewrote what was already recorded")
	}
	records := requireValidDocument(t, after, DocumentEvents)
	if len(records) != 8 {
		t.Fatalf("got %d records, want the 7 already written plus 1\n%s", len(records), after)
	}
	requireEqual(t, "seq continues", at(t, records[7], "event", "seq"), 7)
}

func TestEventWriter_BackfillWritesHistoryOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	history := sampleSession(t)
	summary := v2Event(CompactionSummaryEventID, "system", 0, &genai.Part{Text: "[Session Summary]\nearlier work"})
	history = append([]*session.Event{summary}, history...)

	if err := NewEventWriter(path, sampleMeta()).Backfill(history); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	records := requireValidDocument(t, data, DocumentEvents)
	// The summary of already-compacted history becomes a compaction step.
	requireEqual(t, "summary step", at(t, records[2], "event", "step"), map[string]any{
		"source":     "system",
		"compaction": map[string]any{"boundary": "replace", "summary": "[Session Summary]\nearlier work"},
	})
	if len(records) != 8 {
		t.Fatalf("got %d records, want 8\n%s", len(records), data)
	}
}

func TestEventWriter_TornLastLineIsSealed(t *testing.T) {
	path, data := writeSample(t)
	// A crash mid-write leaves the last line without its end.
	if err := os.WriteFile(path, data[:len(data)-20], 0o644); err != nil {
		t.Fatal(err)
	}
	w := NewEventWriter(path, sampleMeta())
	if err := w.AppendEvent(context.Background(), v2Event("e5", "user", 8*time.Second, &genai.Part{Text: "Still here."})); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(after), "\n"), "\n")
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatalf("the record written after a torn line is not on its own line: %v", err)
	}
	requireEqual(t, "appended text", at(t, last, "event", "step", "content", 0, "text"), "Still here.")

	// The fragment is skipped; everything else still consolidates.
	var out bytes.Buffer
	if err := Consolidate(bytes.NewReader(after), &out); err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	requireValidDocument(t, out.Bytes(), DocumentTrajectories)
}

// TestEventWriter_ModelSetAfterCreation is the "unknown model" bug: a session
// is created before its model is known.
func TestEventWriter_ModelSetAfterCreation(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	meta := sampleMeta()
	meta.Model, meta.Provider = "unknown", ""
	w := NewEventWriter(path, meta)

	// Set before anything is recorded: nothing is written, the header has it.
	if err := w.SetModel("claude-sonnet-4-5"); err != nil {
		t.Fatal(err)
	}
	if w.Exists() {
		t.Fatal("setting the model wrote a document with no events")
	}
	if err := w.AppendEvent(context.Background(), v2Event("e1", "user", 0, &genai.Part{Text: "hi"})); err != nil {
		t.Fatal(err)
	}
	// Changed mid-session: recorded as a patch.
	if err := w.SetModel("claude-opus-5-5"); err != nil {
		t.Fatal(err)
	}
	if err := w.SetModel("claude-opus-5-5"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	records := requireValidDocument(t, data, DocumentEvents)
	if len(records) != 4 {
		t.Fatalf("got %d records, want meta, header, step and one patch\n%s", len(records), data)
	}
	requireEqual(t, "header model", at(t, records[1], "event", "trajectory", "agent", "model", "name"), "claude-sonnet-4-5")
	requireEqual(t, "patched model", at(t, records[3], "event", "trajectory", "agent", "model", "name"), "claude-opus-5-5")

	var out bytes.Buffer
	if err := Consolidate(bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	consolidated := requireValidDocument(t, out.Bytes(), DocumentTrajectories)
	requireEqual(t, "consolidated model", at(t, consolidated[2], "trajectory", "agent", "model", "name"), "claude-opus-5-5")
}

func TestEventWriter_UnknownModelIsOmitted(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, SessionMeta{SessionID: "s", AgentName: "pi-go", Model: "unknown"})
	if err := w.AppendEvent(context.Background(), v2Event("e1", "user", 0, &genai.Part{Text: "hi"})); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	records := requireValidDocument(t, data, DocumentEvents)
	requireEqual(t, "agent", at(t, records[1], "event", "trajectory", "agent"), map[string]any{"name": "pi-go"})
}

func TestEventWriter_CompactionAndBranch(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	ctx := context.Background()
	agent := func(id, text string, offset time.Duration) *session.Event {
		ev := v2Event(id, "pi", offset, &genai.Part{Text: text})
		ev.FinishReason = genai.FinishReasonStop
		return ev
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(w.AppendEvent(ctx, v2Event("e1", "user", 0, &genai.Part{Text: "first"})))
	must(w.AppendEvent(ctx, agent("e2", "answer one", time.Second)))
	must(w.AppendCompaction(v2Start.Add(2*time.Second), CompactionInfo{
		Trigger: "limit", Boundary: "replace", EventIDStart: "e1", EventIDEnd: "e2",
		Summary: "summary", TokensBefore: new(int64(900)), TokensAfter: new(int64(100)),
	}))
	must(w.AppendEvent(ctx, v2Event("e3", "user", 3*time.Second, &genai.Part{Text: "second"})))
	must(w.AppendEvent(ctx, agent("e4", "answer two", 4*time.Second)))
	// The session switches to a branch that forked after e2.
	w.SetBranch("e2", "fork")
	must(w.AppendEvent(ctx, v2Event("e5", "user", 5*time.Second, &genai.Part{Text: "other line"})))

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	records := requireValidDocument(t, data, DocumentEvents)
	requireEqual(t, "branch", at(t, records[len(records)-1], "event", "branch"), map[string]any{
		"after_event_id": "e2", "reason": "fork",
	})

	var out bytes.Buffer
	must(Consolidate(bytes.NewReader(data), &out))
	consolidated := requireValidDocument(t, out.Bytes(), DocumentTrajectories)

	var trunk, side map[string]any
	var trunkSteps, sideSteps []any
	for _, rec := range consolidated {
		switch rec["type"] {
		case RecordTrajectory:
			if rec["trajectory_id"] == "sess-1" {
				trunk = rec["trajectory"].(map[string]any)
			} else {
				side = rec["trajectory"].(map[string]any)
				requireEqual(t, "side trajectory id", rec["trajectory_id"], "sess-1#fork-1")
			}
		case RecordStep:
			if rec["trajectory_id"] == "sess-1" {
				trunkSteps = append(trunkSteps, rec["step"])
			} else {
				sideSteps = append(sideSteps, rec["step"])
			}
		}
	}
	if trunk == nil || side == nil {
		t.Fatalf("want a trunk and one sibling trajectory\n%s", out.String())
	}
	// Trunk: e1, e2, then the new line e5. The compaction and e3/e4 were
	// written after e2 and are left on the sibling.
	requireEqual(t, "trunk steps", len(trunkSteps), 3)
	requireEqual(t, "trunk children", at(t, trunk, "child_trajectory_ids"), []any{"sess-1#fork-1"})
	requireEqual(t, "side parent", at(t, side, "parent_trajectory_id"), "sess-1")
	requireEqual(t, "side reason", at(t, side, "parent_reason"), "fork")
	requireEqual(t, "side parent step", at(t, side, "parent_step_id"), 2)
	requireEqual(t, "side first step", at(t, side, "first_step_id"), 3)
	requireEqual(t, "side steps", len(sideSteps), 3)
	requireEqual(t, "compaction step", at(t, sideSteps[0], "compaction"), map[string]any{
		"trigger": "limit", "boundary": "replace", "event_id_start": "e1", "event_id_end": "e2",
		"summary": "summary", "tokens_before": 900, "tokens_after": 100,
	})
}

func TestEventWriter_SubagentLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	meta := sampleMeta()
	meta.SessionID, meta.ParentSessionID = "child-1", "parent-1"
	w := NewEventWriter(path, meta)
	ctx := context.Background()

	call := v2Event("e1", "pi", 0, &genai.Part{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "subagent", Args: map[string]any{
		"tasks": []any{
			map[string]any{"agent": "explore", "task": "find the bug"},
			map[string]any{"agent": "task", "task": "fix the bug"},
		},
	}}})
	result := v2Event("e2", "pi", time.Second, &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "subagent", Response: map[string]any{
		"mode": "parallel",
		"results": []any{
			map[string]any{"agent": "explore", "session_id": "sub-a"},
			map[string]any{"agent": "task", "session_id": "sub-b"},
		},
	}}})
	for _, ev := range []*session.Event{call, result} {
		if err := w.AppendEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	records := requireValidDocument(t, data, DocumentEvents)
	// The child names its parent.
	requireEqual(t, "parent", at(t, records[1], "event", "trajectory", "parent_trajectory_id"), "parent-1")
	requireEqual(t, "parent reason", at(t, records[1], "event", "trajectory", "parent_reason"), "subagent")

	var out bytes.Buffer
	if err := Consolidate(bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	consolidated := requireValidDocument(t, out.Bytes(), DocumentTrajectories)
	// Every child of a parallel call is linked, not only the first.
	requireEqual(t, "subagent overlay", at(t, consolidated[3], "step", "actions", 0, "canonical"), map[string]any{
		"type": "multi",
		"multi": map[string]any{"actions": []any{
			map[string]any{"type": "subagent", "subagent": map[string]any{"agent_name": "explore", "prompt": "find the bug", "trajectory_id": "sub-a"}},
			map[string]any{"type": "subagent", "subagent": map[string]any{"agent_name": "task", "prompt": "fix the bug", "trajectory_id": "sub-b"}},
		}},
	})
	requireEqual(t, "ancestors", at(t, consolidated[2], "trajectory", "ancestor_trajectory_ids"), []any{"parent-1"})
}

func TestEventWriter_RecordsTraceContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36},
		SpanID:  trace.SpanID{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7},
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	if err := w.AppendEvent(ctx, v2Event("e1", "user", 0, &genai.Part{Text: "hi"})); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	records := requireValidDocument(t, data, DocumentEvents)
	requireEqual(t, "trace context", at(t, records[2], "event", "step", "extensions", ExtOTel), map[string]any{
		"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736", "span_id": "00f067aa0ba902b7",
	})
}

func TestEventWriter_CallsWithoutIDsArePaired(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	ctx := context.Background()
	call := v2Event("e1", "pi", 0,
		&genai.Part{FunctionCall: &genai.FunctionCall{Name: "read", Args: map[string]any{"file_path": "a.go", "offset": float64(10), "limit": float64(5)}}},
		&genai.Part{FunctionCall: &genai.FunctionCall{Name: "read", Args: map[string]any{"file_path": "b.go"}}},
	)
	result := v2Event("e2", "pi", time.Second,
		&genai.Part{FunctionResponse: &genai.FunctionResponse{Name: "read", Response: map[string]any{"content": "A"}}},
		&genai.Part{FunctionResponse: &genai.FunctionResponse{Name: "read", Response: map[string]any{"content": "B"}}},
	)
	for _, ev := range []*session.Event{call, result} {
		if err := w.AppendEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	requireValidDocument(t, data, DocumentEvents)

	var out bytes.Buffer
	if err := Consolidate(bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	consolidated := requireValidDocument(t, out.Bytes(), DocumentTrajectories)
	actions := at(t, consolidated[3], "step", "actions").([]any)
	requireEqual(t, "first result", at(t, actions[0], "output", 0, "data", "content"), "A")
	requireEqual(t, "second result", at(t, actions[1], "output", 0, "data", "content"), "B")
	requireEqual(t, "line range", at(t, actions[0], "canonical", "file_read"), map[string]any{
		"path": "a.go", "line_start": 10, "line_end": 14,
	})
}

func TestCanonicalCall(t *testing.T) {
	tests := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"bash", map[string]any{"command": "ls"}, `{"shell_command":{"command":"ls"}}`},
		{"bash", map[string]any{}, `null`},
		{"write", map[string]any{"file_path": "a", "content": "x"}, `{"file_write":{"operation":"create","path":"a"}}`},
		// The search tool registers as grep or ripgrep depending on the host.
		{"grep", map[string]any{"pattern": "TODO", "path": "internal"}, `{"file_search":{"directory":"internal","query":"TODO"}}`},
		{"ripgrep", map[string]any{"pattern": "TODO"}, `{"file_search":{"query":"TODO"}}`},
		{"find", map[string]any{"pattern": "*.go"}, `{"file_list":{"directory":".","glob_pattern":"*.go","recurse":true}}`},
		{"ls", map[string]any{"path": "cmd"}, `{"file_list":{"directory":"cmd"}}`},
		{"tree", map[string]any{}, `{"file_list":{"directory":".","recurse":true}}`},
		{"web_search", map[string]any{"query": "atif"}, `{"search":{"query":"atif","source":"web"}}`},
		{"subagent", map[string]any{"agent": "explore", "task": "look"}, `{"subagent":{"agent_name":"explore","prompt":"look"}}`},
		{"lsp-hover", map[string]any{"file": "a.go"}, `null`},
	}
	for _, tt := range tests {
		got, err := json.Marshal(canonicalCall(tt.tool, tt.args))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tt.want {
			t.Errorf("canonicalCall(%q, %v) = %s, want %s", tt.tool, tt.args, got, tt.want)
		}
	}
}

func TestStopReason(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*session.Event)
		hasCalls bool
		want     string
	}{
		{"stop", func(e *session.Event) { e.FinishReason = genai.FinishReasonStop }, false, "completed"},
		{"stop with calls", func(e *session.Event) { e.FinishReason = genai.FinishReasonStop }, true, "tools"},
		{"max tokens", func(e *session.Event) { e.FinishReason = genai.FinishReasonMaxTokens }, false, "max_tokens"},
		{"safety", func(e *session.Event) { e.FinishReason = genai.FinishReasonSafety }, false, "refused"},
		{"interrupted", func(e *session.Event) { e.Interrupted = true }, true, stopCancelled},
		{"error", func(e *session.Event) { e.ErrorCode = "429" }, false, "errored"},
		{"none", func(*session.Event) {}, false, ""},
	}
	for _, tt := range tests {
		ev := &session.Event{}
		tt.mutate(ev)
		if got, _ := stopReason(ev, tt.hasCalls); got != tt.want {
			t.Errorf("%s: stopReason = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestEventWriter_InlineMediaIsReferencedNotEmbedded(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, sampleMeta())
	image := bytes.Repeat([]byte{0xff}, 4096)
	ev := v2Event("e1", "user", 0,
		&genai.Part{Text: "what is this?"},
		&genai.Part{InlineData: &genai.Blob{MIMEType: "image/png", Data: image}},
	)
	if err := w.AppendEvent(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if bytes.Contains(data, []byte("/////")) {
		t.Error("the image bytes were embedded in the document")
	}
	sum := sha256.Sum256(image)
	records := requireValidDocument(t, data, DocumentEvents)
	requireEqual(t, "media part", at(t, records[2], "event", "step", "content", 1, "source"), map[string]any{
		"media_type": "image/png",
		"digest":     "urn:sha256:" + hex.EncodeToString(sum[:]),
		"size_bytes": 4096,
	})
}
