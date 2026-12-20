package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/atif"
)

// readATIFLines decodes an NDJSON document.
func readATIFLines(t *testing.T, data []byte) []atif.Record {
	t.Helper()
	var out []atif.Record
	for _, line := range bytes.Split(bytes.TrimRight(data, "\n"), []byte{'\n'}) {
		var rec atif.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("decoding %s: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func readATIFEvents(t *testing.T, dir, sessionID string) []atif.Record {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, sessionID, atif.EventsFileName))
	if err != nil {
		t.Fatalf("reading the events document: %v", err)
	}
	return readATIFLines(t, data)
}

// consolidateSession consolidates a session's events document.
func consolidateSession(t *testing.T, dir, sessionID string) []atif.Record {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, sessionID, atif.EventsFileName))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := atif.Consolidate(bytes.NewReader(data), &out); err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	return readATIFLines(t, out.Bytes())
}

func atifTextEvent(id, author, text string, offset time.Duration) *session.Event {
	ev := &session.Event{ID: id, Author: author, Timestamp: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC).Add(offset)}
	role := genai.RoleModel
	if author == "user" {
		role = genai.RoleUser
	}
	ev.Content = genai.NewContentFromText(text, genai.Role(role))
	if author != "user" {
		ev.FinishReason = genai.FinishReasonStop
	}
	return ev
}

func newATIFSession(t *testing.T) (svc *FileService, dir string, sess session.Session) {
	t.Helper()
	dir = t.TempDir()
	svc, err := NewFileService(dir)
	if err != nil {
		t.Fatalf("NewFileService: %v", err)
	}
	resp, err := svc.Create(context.Background(), &session.CreateRequest{AppName: "pi-go", UserID: "u"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return svc, dir, resp.Session
}

// TestATIFModelReachesTheTrajectories reproduces the bug that left almost
// every recorded trajectory naming its model "unknown": the session is
// created first and told its model afterwards, the way the agent does it.
func TestATIFModelReachesTheTrajectories(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()

	if err := svc.SetSessionModel(id, "claude-sonnet-4-5"); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetSessionVersion(id, "1.4.2+a1b2c3d"); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetSessionProvider(id, "anthropic", ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.AppendEvent(ctx, sess, atifTextEvent("e1", "user", "hello", 0)); err != nil {
		t.Fatal(err)
	}

	var v1 atif.Trajectory
	data, err := os.ReadFile(filepath.Join(dir, id, "trajectory.atif.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &v1); err != nil {
		t.Fatal(err)
	}
	if v1.Agent.ModelName != "claude-sonnet-4-5" || v1.Agent.Version != "1.4.2+a1b2c3d" {
		t.Errorf("v1 agent = %+v, want the model and version the session was given", v1.Agent)
	}

	records := readATIFEvents(t, dir, id)
	if len(records) != 3 {
		t.Fatalf("got %d records, want meta, header and one step", len(records))
	}
	if records[0].Meta == nil || records[0].Meta.SchemaVersion != atif.SchemaVersionV2 || records[0].Meta.DocumentType != atif.DocumentEvents {
		t.Errorf("meta = %+v", records[0].Meta)
	}
	agent := records[1].Event.Trajectory.Agent
	if agent.Name != "pi-go" || agent.Version != "1.4.2+a1b2c3d" || agent.Model == nil ||
		agent.Model.Name != "claude-sonnet-4-5" || agent.Model.Provider != "anthropic" {
		t.Errorf("v2 agent = %+v model %+v", agent, agent.Model)
	}
	if envs := records[1].Event.Trajectory.Environments; len(envs) != 1 || envs[0].Cwd == "" || envs[0].OS == "" {
		t.Errorf("environments = %+v, want the host and working directory", envs)
	}
}

// TestATIFEventsSurviveResume checks that reloading a session in a new
// process continues its events document instead of recording it again.
func TestATIFEventsSurviveResume(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	for i := range 3 {
		if err := svc.AppendEvent(ctx, sess, atifTextEvent(fmt.Sprintf("e%d", i), "user", "message", time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	before := len(readATIFEvents(t, dir, id))

	resumed, err := NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := resumed.Get(ctx, &session.GetRequest{AppName: "pi-go", UserID: "u", SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(readATIFEvents(t, dir, id)); n != before {
		t.Fatalf("loading the session changed the events document from %d to %d records", before, n)
	}
	if err := resumed.AppendEvent(ctx, got.Session, atifTextEvent("e3", "user", "after resume", 3*time.Second)); err != nil {
		t.Fatal(err)
	}
	records := readATIFEvents(t, dir, id)
	if len(records) != before+1 {
		t.Fatalf("got %d records after one more event, want %d", len(records), before+1)
	}
	if last := records[len(records)-1].Event; last.EventID != "e3" || *last.Seq != int64(before) {
		t.Errorf("last event = %s seq %d, want e3 seq %d", last.EventID, *last.Seq, before)
	}
}

// TestATIFEventsBackfilledForOlderSessions checks that a session recorded
// before pi-go wrote v2 gets its events document when it is next loaded.
func TestATIFEventsBackfilledForOlderSessions(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	for i := range 3 {
		if err := svc.AppendEvent(ctx, sess, atifTextEvent(fmt.Sprintf("e%d", i), "user", "message", time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(dir, id, atif.EventsFileName)); err != nil {
		t.Fatal(err)
	}

	older, err := NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := older.Get(ctx, &session.GetRequest{AppName: "pi-go", UserID: "u", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	steps := 0
	for _, rec := range consolidateSession(t, dir, id) {
		if rec.Type == atif.RecordStep {
			steps++
		}
	}
	if steps != 3 {
		t.Errorf("the backfilled document consolidates to %d steps, want 3", steps)
	}
}

// TestATIFClearIsRecordedNotErased checks the difference between the two
// files on /clear: the v1 trajectory starts over, and the v2 events document
// keeps the history and records that the context was dropped.
func TestATIFClearIsRecordedNotErased(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	for i, text := range []string{"the first message of the session", "the second message of the session"} {
		if err := svc.AppendEvent(ctx, sess, atifTextEvent(fmt.Sprintf("e%d", i), "user", text, time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.ClearEvents(id, "pi-go", "u"); err != nil {
		t.Fatal(err)
	}
	if err := svc.AppendEvent(ctx, sess, atifTextEvent("e2", "user", "three", 5*time.Second)); err != nil {
		t.Fatal(err)
	}

	var steps []*atif.StepV2
	for _, rec := range consolidateSession(t, dir, id) {
		if rec.Type == atif.RecordStep {
			steps = append(steps, rec.Step)
		}
	}
	if len(steps) != 4 {
		t.Fatalf("got %d steps, want the two before the clear, the clear and the one after", len(steps))
	}
	c := steps[2].Compaction
	if c == nil || c.Trigger != "manual" || c.Boundary != "truncate" || c.EventIDStart != "e0" || c.EventIDEnd != "e1" {
		t.Fatalf("clear step compaction = %+v", c)
	}
	if c.StepIDStart == nil || *c.StepIDStart != 1 || c.StepIDEnd == nil || *c.StepIDEnd != 2 {
		t.Errorf("clear covers steps %v..%v, want 1..2", c.StepIDStart, c.StepIDEnd)
	}
	if c.TokensAfter == nil || *c.TokensAfter != 0 || c.TokensBefore == nil || *c.TokensBefore == 0 {
		t.Errorf("clear tokens = %+v, want a positive count dropping to 0", c)
	}
}

// TestATIFManualCompactionIsRecorded checks that /compact lands in the events
// document as a compaction step carrying the summary.
func TestATIFManualCompactionIsRecorded(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	long := string(bytes.Repeat([]byte("word "), 400))
	for i := range 6 {
		if err := svc.AppendEvent(ctx, sess, atifTextEvent(fmt.Sprintf("e%d", i), "user", long, time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	summarizer := func([]*session.Event) (string, error) { return "what happened so far", nil }
	if err := svc.Compact(id, "pi-go", "u", summarizer, CompactConfig{MaxTokens: 100, KeepRecent: 2}); err != nil {
		t.Fatal(err)
	}

	records := readATIFEvents(t, dir, id)
	c := records[len(records)-1].Event.Step.Compaction
	if c == nil {
		t.Fatalf("the last event is not a compaction: %+v", records[len(records)-1].Event)
	}
	if c.Trigger != "manual" || c.Boundary != "replace" || c.Summary != "what happened so far" ||
		c.EventIDStart != "e0" || c.EventIDEnd != "e3" {
		t.Errorf("compaction = %+v", c)
	}
	if c.TokensBefore == nil || c.TokensAfter == nil || *c.TokensAfter >= *c.TokensBefore {
		t.Errorf("compaction tokens = %v -> %v, want a reduction", c.TokensBefore, c.TokensAfter)
	}
}

// TestATIFBranchSwitchLeavesASiblingTrajectory checks that switching branches
// is recorded as a jump, so the line left behind consolidates to a sibling
// trajectory instead of being spliced into the new one.
func TestATIFBranchSwitchLeavesASiblingTrajectory(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.AppendEvent(ctx, sess, atifTextEvent("e0", "user", "shared", 0)))
	must(svc.AppendEvent(ctx, sess, atifTextEvent("e1", "pi", "shared answer", time.Second)))
	must(svc.CreateBranch(id, "pi-go", "u", "alt"))
	must(svc.AppendEvent(ctx, sess, atifTextEvent("e2", "user", "main only", 2*time.Second)))
	must(svc.SwitchBranch(id, "pi-go", "u", "alt"))
	must(svc.AppendEvent(ctx, sess, atifTextEvent("e3", "user", "alt only", 3*time.Second)))

	texts := make(map[string][]string)
	parents := make(map[string]string)
	for _, rec := range consolidateSession(t, dir, id) {
		switch rec.Type {
		case atif.RecordTrajectory:
			parents[rec.TrajectoryID] = rec.Trajectory.ParentTrajectoryID
		case atif.RecordStep:
			texts[rec.TrajectoryID] = append(texts[rec.TrajectoryID], *rec.Step.Content[0].Text)
		}
	}
	side := id + "#fork-1"
	if got := fmt.Sprint(texts[id]); got != "[shared shared answer alt only]" {
		t.Errorf("trunk steps = %s", got)
	}
	if got := fmt.Sprint(texts[side]); got != "[main only]" {
		t.Errorf("sibling steps = %s", got)
	}
	if parents[side] != id {
		t.Errorf("sibling parent = %q, want %q", parents[side], id)
	}
}

// TestATIFChildSessionNamesItsParent checks that a session spawned by another
// session records the parent in its trajectory header.
func TestATIFChildSessionNamesItsParent(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	if err := svc.UpdateAgentContext(id, &AgentContext{AgentType: "worker", ParentID: "parent-session"}); err != nil {
		t.Fatal(err)
	}
	// A new process picks the agent context up from meta.json.
	child, err := NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := child.Get(ctx, &session.GetRequest{AppName: "pi-go", UserID: "u", SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := child.AppendEvent(ctx, got.Session, atifTextEvent("e1", "user", "do the task", 0)); err != nil {
		t.Fatal(err)
	}
	header := readATIFEvents(t, dir, id)[1].Event.Trajectory
	if header.ParentTrajectoryID != "parent-session" || header.ParentReason != "subagent" {
		t.Errorf("header parent = %q (%q), want parent-session (subagent)", header.ParentTrajectoryID, header.ParentReason)
	}
}

// TestATIFEventsFailureIsNotFatal checks that the session keeps working when
// the events document cannot be written: it is a derived record, and losing
// it must never lose the session.
func TestATIFEventsFailureIsNotFatal(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	if err := svc.AppendEvent(ctx, sess, atifTextEvent("e1", "user", "the first message of the session", 0)); err != nil {
		t.Fatal(err)
	}
	// Put a non-empty directory where the document belongs.
	doc := filepath.Join(dir, id, atif.EventsFileName)
	if err := os.Remove(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(doc, "in-the-way"), 0o755); err != nil {
		t.Fatal(err)
	}

	steps := map[string]func() error{
		"AppendEvent": func() error {
			return svc.AppendEvent(ctx, sess, atifTextEvent("e2", "user", "the second message of the session", time.Second))
		},
		"SetSessionModel":    func() error { return svc.SetSessionModel(id, "another-model") },
		"SetSessionVersion":  func() error { return svc.SetSessionVersion(id, "9.9.9") },
		"SetSessionProvider": func() error { return svc.SetSessionProvider(id, "another-provider", "") },
		"ClearEvents":        func() error { return svc.ClearEvents(id, "pi-go", "u") },
	}
	for _, name := range []string{"AppendEvent", "SetSessionModel", "SetSessionVersion", "SetSessionProvider", "ClearEvents"} {
		if err := steps[name](); err != nil {
			t.Errorf("%s failed because the events document is unwritable: %v", name, err)
		}
	}
	// A reload, which tries to backfill the document, also still works.
	fresh, err := NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Get(ctx, &session.GetRequest{AppName: "pi-go", UserID: "u", SessionID: id}); err != nil {
		t.Errorf("loading the session failed: %v", err)
	}
	var out bytes.Buffer
	if err := fresh.ExportTrajectory(id, &out); err == nil {
		t.Error("exporting an unreadable events document reported no error")
	}
}

// TestATIFAutoCompactionIsRecorded checks that an automatic summarization is
// written to the events document with the limit trigger.
func TestATIFAutoCompactionIsRecorded(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	long := string(bytes.Repeat([]byte("word "), 400))
	for i := range 8 {
		author := "user"
		if i%2 == 1 {
			author = "pi"
		}
		if err := svc.AppendEvent(ctx, sess, atifTextEvent(fmt.Sprintf("e%d", i), author, long, time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	cfg := DefaultAutoCompactConfig()
	cfg.KeepRecentEvents = 2
	summarizer := func([]*session.Event) (string, error) { return "summary of the first part", nil }
	// A body at the size of the window forces the summarize stage.
	outcome, err := svc.AutoCompact(id, "pi-go", "u", 1000, 1000, cfg, summarizer)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Action != CompactionSummarize {
		t.Fatalf("outcome = %v, want a summarization", outcome.Action)
	}
	records := readATIFEvents(t, dir, id)
	c := records[len(records)-1].Event.Step.Compaction
	if c == nil || c.Trigger != "limit" || c.Boundary != "replace" || c.Summary != "summary of the first part" || c.EventIDStart != "e0" {
		t.Fatalf("compaction = %+v", c)
	}
	if c.TokensBefore == nil || *c.TokensBefore != int64(outcome.TokensBefore) || c.TokensAfter == nil || *c.TokensAfter != int64(outcome.TokensAfter) {
		t.Errorf("compaction tokens = %+v, want the outcome's %d -> %d", c, outcome.TokensBefore, outcome.TokensAfter)
	}
}
