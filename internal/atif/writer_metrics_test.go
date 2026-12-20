package atif

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func readV1(t *testing.T, path string) Trajectory {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var traj Trajectory
	if err := json.Unmarshal(data, &traj); err != nil {
		t.Fatal(err)
	}
	return traj
}

// TestWriterRecordsWhatTheSessionKnows covers the fields the v1 trajectory
// used to leave out although the session had them: the model once it is set,
// the build, token usage per step and in total, reasoning, and which tool
// calls failed.
func TestWriterRecordsWhatTheSessionKnows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trajectory.atif.json")
	// A session is created before its model is known.
	w := NewWriter(path, SessionMeta{SessionID: "s", AgentName: "pi-go", Model: "unknown"})
	w.SetModel("claude-sonnet-4-5")
	w.SetVersion("1.4.2+a1b2c3d")

	for _, ev := range sampleSession(t) {
		if err := w.AppendEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	traj := readV1(t, path)

	if traj.Agent.ModelName != "claude-sonnet-4-5" || traj.Agent.Version != "1.4.2+a1b2c3d" {
		t.Errorf("agent = %+v, want the model and version that were set", traj.Agent)
	}
	if len(traj.Steps) != 4 {
		t.Fatalf("got %d steps, want 4", len(traj.Steps))
	}
	call := traj.Steps[1]
	if call.ReasoningContent != "The tests live in auth." {
		t.Errorf("reasoning_content = %q", call.ReasoningContent)
	}
	if call.ModelName != "claude-sonnet-4-5" {
		t.Errorf("step model_name = %q", call.ModelName)
	}
	want := Metrics{PromptTokens: 1200, CompletionTokens: 55, CachedTokens: 1000}
	if !reflect.DeepEqual(call.Metrics, &want) {
		t.Errorf("step metrics = %+v, want %+v", call.Metrics, want)
	}
	failed, _ := json.Marshal(traj.Steps[2].Extra["errored_call_ids"])
	if string(failed) != `["call_2"]` {
		t.Errorf("errored_call_ids = %s, want only the failed call", failed)
	}
	total := Metrics{PromptTokens: 2500, CompletionTokens: 75, CachedTokens: 1000}
	if !reflect.DeepEqual(traj.FinalMetrics, &total) {
		t.Errorf("final_metrics = %+v, want %+v", traj.FinalMetrics, total)
	}
}

// TestWriterBatchesMidTurnFlushes checks the rewrite batching: tool calls and
// results inside a turn wait for the next flush, and a message never waits.
func TestWriterBatchesMidTurnFlushes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trajectory.atif.json")
	w := NewWriter(path, SessionMeta{SessionID: "s", AgentName: "pi-go"})
	clock := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return clock }

	toolCall := func(id string) *session.Event {
		return v2Event(id, "pi", 0, &genai.Part{FunctionCall: &genai.FunctionCall{ID: id, Name: "bash"}})
	}
	toolResult := func(id string) *session.Event {
		return v2Event(id+"r", "pi", 0, &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: id, Name: "bash", Response: map[string]any{"stdout": ""}}})
	}
	must := func(ev *session.Event) {
		t.Helper()
		if err := w.AppendEvent(ev); err != nil {
			t.Fatal(err)
		}
	}

	must(v2Event("u", "user", 0, &genai.Part{Text: "go"}))
	if got := w.FlushCount(); got != 1 {
		t.Fatalf("a user message flushed %d times, want 1", got)
	}
	// Forty tool events inside the flush interval: none rewrites the file.
	for i := range 20 {
		id := string(rune('a' + i))
		must(toolCall(id))
		must(toolResult(id))
	}
	if got := w.FlushCount(); got != 1 {
		t.Errorf("mid-turn tool events flushed %d more times, want 0", got-1)
	}
	if got := len(readV1(t, path).Steps); got != 1 {
		t.Errorf("file has %d steps mid-turn, want the 1 flushed", got)
	}
	// Once the interval has passed, the next tool event does flush.
	clock = clock.Add(flushInterval)
	must(toolCall("late"))
	if got := w.FlushCount(); got != 2 {
		t.Errorf("flush count after the interval = %d, want 2", got)
	}
	// The answer that ends the turn flushes at once, and nothing is missing.
	must(toolResult("late"))
	must(v2Event("done", "pi", 0, &genai.Part{Text: "done"}))
	if got := w.FlushCount(); got != 3 {
		t.Errorf("flush count after the final answer = %d, want 3", got)
	}
	if got := len(readV1(t, path).Steps); got != 44 {
		t.Errorf("file has %d steps after the turn, want all 44", got)
	}
}

// TestWriterCloseWritesPendingSteps checks that steps still waiting when the
// writer is closed are not lost.
func TestWriterCloseWritesPendingSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trajectory.atif.json")
	w := NewWriter(path, SessionMeta{SessionID: "s", AgentName: "pi-go"})
	clock := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return clock }

	if err := w.AppendEvent(v2Event("u", "user", 0, &genai.Part{Text: "go"})); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendEvent(v2Event("c", "pi", 0, &genai.Part{FunctionCall: &genai.FunctionCall{ID: "c", Name: "bash"}})); err != nil {
		t.Fatal(err)
	}
	if got := len(readV1(t, path).Steps); got != 1 {
		t.Fatalf("file has %d steps before Close, want 1", got)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := len(readV1(t, path).Steps); got != 2 {
		t.Errorf("file has %d steps after Close, want 2", got)
	}
}
