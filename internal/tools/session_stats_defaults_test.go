package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// writeWorkSession records a session of the given number of turns, each a user
// message answered by a model event that calls bash three times, by
// marshaling the events the session store itself writes.
func writeWorkSession(t *testing.T, root, id string, turns int) {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	start := time.Now().Add(-time.Hour)
	for i := range turns {
		user := &session.Event{ID: fmt.Sprintf("u%d", i), Author: "user", Timestamp: start.Add(time.Duration(i) * time.Second)}
		user.Content = genai.NewContentFromText("next", genai.RoleUser)
		model := &session.Event{ID: fmt.Sprintf("m%d", i), Author: "pi", Timestamp: user.Timestamp.Add(time.Millisecond)}
		model.TurnComplete = true
		model.Content = &genai.Content{Role: genai.RoleModel}
		for j := range 3 {
			model.Content.Parts = append(model.Content.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{
				ID: fmt.Sprintf("c%d-%d", i, j), Name: "bash", Args: map[string]any{"command": "echo ok"},
			}})
		}
		for _, ev := range []*session.Event{user, model} {
			if err := enc.Encode(ev); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestSessionStatsDefaultsDoNotFlagOrdinaryWork pins the default thresholds
// to their purpose. A nine-turn session with 27 tool calls is ordinary work:
// the old defaults (5 turns, 20 tool calls) flagged it, and with it most of
// the sessions in any real window. A session that really does run long must
// still be flagged.
func TestSessionStatsDefaultsDoNotFlagOrdinaryWork(t *testing.T) {
	root := t.TempDir()
	writeWorkSession(t, root, "ordinary", 9)
	writeWorkSession(t, root, "runaway", 60)

	out, err := sessionStatsHandler(SessionStatsInput{SessionDir: root, Hours: 24})
	if err != nil {
		t.Fatalf("sessionStatsHandler: %v", err)
	}
	if out.TotalSessions != 2 {
		t.Fatalf("TotalSessions = %d, want 2", out.TotalSessions)
	}
	if out.AnomalousSessions != 1 {
		t.Errorf("AnomalousSessions = %d, want only the runaway session\n%s", out.AnomalousSessions, out.Content)
	}

	// The same window at the old defaults flags both, which is what made the
	// report noise.
	old, err := sessionStatsHandler(SessionStatsInput{SessionDir: root, Hours: 24, HighTurns: 5, HighToolCalls: 20})
	if err != nil {
		t.Fatalf("sessionStatsHandler: %v", err)
	}
	if old.AnomalousSessions != 2 {
		t.Errorf("at the old thresholds AnomalousSessions = %d, want 2", old.AnomalousSessions)
	}
}
