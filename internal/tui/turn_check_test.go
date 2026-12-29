package tui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	llmmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/appinit"
	"github.com/dimetron/pi-go/internal/atif"
	"github.com/dimetron/pi-go/internal/checkpoint"
	"github.com/dimetron/pi-go/internal/extension"
	agentrun "github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
	"github.com/dimetron/pi-go/internal/tools"
)

func todoStep(id string, statuses ...string) runtest.Step {
	items := make([]any, len(statuses))
	for i, s := range statuses {
		items[i] = map[string]any{"content": "item", "status": s}
	}
	return runtest.Step{Resp: &llmmodel.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{
		FunctionCall: &genai.FunctionCall{ID: id, Name: tools.TodoToolName, Args: map[string]any{"todos": items}},
	}}}}}
}

// todoTool returns the registered todo tool.
func todoTool(t *testing.T) tool.Tool {
	t.Helper()
	sb, err := tools.NewSandbox(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	core, err := tools.CoreTools(sb)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range core {
		if c.Name() == tools.TodoToolName {
			return c
		}
	}
	t.Fatal("no todo tool")
	return nil
}

// runChecked runs one input over scripted steps the way the TUI does. It
// returns the outcome, the notices and the stats records.
func runChecked(t *testing.T, hooks []extension.HookConfig, steps ...runtest.Step) (*runtest.Agent, agentrun.Outcome, []string, []map[string]any) {
	t.Helper()
	ag := runtest.NewAgent(t, runtest.Options{Steps: steps, Tools: []tool.Tool{todoTool(t)}})
	m := &model{}
	m.cfg.SessionService, m.cfg.SessionID = ag.Svc, ag.SessionID
	var deps *appinit.RunDeps
	sess, err := deps.NewCheckedSession(ag, ag.SessionID, newTurnCheck(hooks, nil, m.statsRecorder()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Shutdown(agentrun.ShutdownWait) })
	events, detach := sess.Subscribe()
	defer detach()
	if err := sess.Submit(agentrun.Input{Text: "go"}, agentrun.FollowUp); err != nil {
		t.Fatal(err)
	}
	var notices []string
	deadline := time.After(30 * time.Second)
	for {
		select {
		case ev := <-events:
			if text, ok := agentrun.NoticeText(ev); ok {
				notices = append(notices, text)
			}
			if ev.Kind == agentrun.KindTurnEnd {
				return ag, ev.Outcome, notices, statsRecords(t, filepath.Join(ag.Dir, ag.SessionID))
			}
		case <-deadline:
			t.Fatal("the turn did not end")
		}
	}
}

func statsRecords(t *testing.T, sessionDir string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(sessionDir, atif.EventsFileName))
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for line := range strings.Lines(string(raw)) {
		var rec atif.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Extension != nil {
			out = append(out, rec.Extension.Data)
		}
	}
	return out
}

func TestTurnWithOpenTodosIsSentBackOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		steps []runtest.Step
		calls int
		open  []float64
	}{
		"updated":   {[]runtest.Step{todoStep("1", "in_progress", "pending"), runtest.Reply("report"), todoStep("2", "completed", "completed"), runtest.Reply("updated")}, 4, []float64{2, 0}},
		"left open": {[]runtest.Step{todoStep("1", "in_progress"), runtest.Reply("report"), runtest.Reply("blocked")}, 3, []float64{1, 1}},
		"all done":  {[]runtest.Step{todoStep("1", "completed", "cancelled"), runtest.Reply("report")}, 2, []float64{0}}, //nolint:misspell // the status name
		"no list":   {[]runtest.Step{runtest.Reply("report")}, 1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			ag, outcome, notices, stats := runChecked(t, nil, tc.steps...)
			if outcome != agentrun.OutcomeDone || ag.Model.Calls() != tc.calls {
				t.Errorf("outcome %v after %d model calls, want done after %d", outcome, ag.Model.Calls(), tc.calls)
			}
			if want := min(len(tc.open), 2) - 1; len(notices) != max(want, 0) {
				t.Errorf("notices = %v", notices)
			}
			if len(stats) != len(tc.open) {
				t.Fatalf("stats = %v, want %d records", stats, len(tc.open))
			}
			for i, open := range tc.open {
				if stats[i]["event"] != "todo_check" || stats[i]["open"] != open {
					t.Errorf("record %d = %v, want %v open", i, stats[i], open)
				}
			}
		})
	}
}

func TestTurnEndHookSendsTheModelBack(t *testing.T) {
	marker := filepath.ToSlash(filepath.Join(t.TempDir(), "ran"))
	hook := extension.HookConfig{Event: extension.EventTurnEnd, Timeout: 20,
		Command: `if [ -f "` + marker + `" ]; then exit 0; fi; touch "` + marker + `"; echo "tests failed"; exit 1`}
	ag, outcome, notices, stats := runChecked(t, []extension.HookConfig{hook}, runtest.Reply("done"), runtest.Reply("fixed"))
	if outcome != agentrun.OutcomeDone || ag.Model.Calls() != 2 || len(notices) != 1 {
		t.Fatalf("outcome %v calls %d notices %v", outcome, ag.Model.Calls(), notices)
	}
	if last := strings.Join(ag.Model.Requests()[1], "\n"); !strings.Contains(last, "tests failed") {
		t.Errorf("the hook output did not reach the model: %s", last)
	}
	if len(stats) != 2 || stats[0]["result"] != "failed" || stats[1]["result"] != "passed" {
		t.Errorf("stats = %v", stats)
	}
}

func TestTurnEndHookIsBounded(t *testing.T) {
	ag, outcome, notices, _ := runChecked(t,
		[]extension.HookConfig{{Event: extension.EventTurnEnd, Command: "exit 1", Timeout: 20}},
		runtest.Repeat(maxHookSendBacks+1, runtest.Reply("done"))...)
	if outcome != agentrun.OutcomeDone || ag.Model.Calls() != maxHookSendBacks+1 {
		t.Fatalf("outcome %v calls %d", outcome, ag.Model.Calls())
	}
	if last := notices[len(notices)-1]; !strings.Contains(last, "still fails") {
		t.Errorf("last notice = %q", last)
	}
}

// A hook limited to tools the turn did not use is skipped, and one that times
// out is reported without holding the turn.
func TestTurnEndHookSkippedOrWithoutVerdict(t *testing.T) {
	ag, _, notices, stats := runChecked(t, []extension.HookConfig{
		{Event: extension.EventTurnEnd, Command: "exit 1", Tools: []string{"write"}},
		{Event: "turn_complete", Command: "exit 1"},
		{Event: extension.EventTurnEnd, Command: "sleep 30", Timeout: 1},
	}, runtest.Reply("done"))
	if ag.Model.Calls() != 1 || len(notices) != 1 || !strings.Contains(notices[0], "gave no result") {
		t.Errorf("calls %d notices %v", ag.Model.Calls(), notices)
	}
	if len(stats) != 1 || stats[0]["result"] != "error" {
		t.Errorf("stats = %v", stats)
	}
}

func TestTakeRecorded(t *testing.T) {
	var got []map[string]any
	rec := statsFunc(func(event string, data map[string]any) {
		if event != "checkpoint" {
			t.Errorf("event = %q", event)
		}
		got = append(got, data)
	})
	var none *checkpointer
	none.takeRecorded(context.Background(), "p", rec)

	dir := gitRepo(t)
	putFile(t, filepath.Join(dir, "a.txt"), "1")
	c := newCheckpointer(openTestStore(t, dir))
	c.takeRecorded(context.Background(), "p", rec)
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	c.takeRecorded(context.Background(), "p", rec)
	c.off = true
	c.takeRecorded(context.Background(), "p", rec)

	var results []any
	for _, d := range got {
		results = append(results, d["result"])
	}
	if len(got) != 4 || results[0] != "unavailable" || results[1] != "ok" || results[2] != "failed" || results[3] != "off" {
		t.Fatalf("results = %v", results)
	}
	if got[1]["files"] != 1 || got[2]["error"] == "" {
		t.Errorf("records = %v", got)
	}
}

func openTestStore(t *testing.T, project string) *checkpoint.Store {
	t.Helper()
	s, err := checkpoint.Open(context.Background(), checkpoint.Config{SessionDir: t.TempDir(), Project: project, Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
