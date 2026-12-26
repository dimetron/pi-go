package tools

import (
	"context"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"google.golang.org/adk/v2/session"

	"github.com/dimetron/pi-go/internal/subagent"
)

// fakeChildOrch returns an orchestrator whose pi binary is a bash script
// emitting the given shell body, standing in for `pi --mode json`.
func fakeChildOrch(t *testing.T, body string) *subagent.Orchestrator {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake child is a bash script")
	}
	path := filepath.Join(t.TempDir(), "fake-pi")
	if err := os.WriteFile(path, []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	agents, err := subagent.LoadBundledAgents()
	if err != nil {
		t.Fatal(err)
	}
	orch := subagent.NewOrchestrator(defaultConfigPtr(), "", agents)
	orch.SetPiBinary(path)
	t.Cleanup(orch.Shutdown)
	return orch
}

const answeredChild = `
printf '{"type":"message_start","session_id":"child-sess"}\n'
printf '{"type":"tool_call","tool_name":"write","tool_input":{"file_path":"/w/a.go","content":"x"}}\n'
printf '{"type":"tool_call","tool_name":"edit","tool_input":{"file_path":"/w/b.go"}}\n'
printf '{"type":"tool_call","tool_name":"edit","tool_input":{"file_path":"/w/a.go"}}\n'
printf '{"type":"tool_call","tool_name":"read","tool_input":{"file_path":"/w/c.go"}}\n'
printf '{"type":"text_delta","delta":"All done.\\n\\nSecond paragraph."}\n'
printf '{"type":"message_end","usage":{"input_tokens":100,"output_tokens":20,"cached_tokens":30,"total_tokens":120,"cost_usd":0.5}}\n'
`

func TestSubagentSingleResultShape(t *testing.T) {
	orch := fakeChildOrch(t, answeredChild)
	out, err := subagentHandler(nil, orch, SubagentInput{Agent: "explore", Task: "go"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := out.Results[0]
	if r.Status != StatusAnswered {
		t.Fatalf("status = %q (%s)", r.Status, r.Error)
	}
	if r.Summary != "All done." || !strings.Contains(r.Result, "Second paragraph.") {
		t.Errorf("summary/result = %q / %q", r.Summary, r.Result)
	}
	if r.SessionID != "child-sess" {
		t.Errorf("session = %q", r.SessionID)
	}
	if got := strings.Join(r.FilesChanged, ","); got != "/w/a.go,/w/b.go" {
		t.Errorf("files_changed = %q, want write/edit paths deduped in first-use order", got)
	}
	if r.Usage == nil || r.Usage.InputTokens != 100 || r.Usage.TotalTokens != 120 || r.Usage.CostUSD != 0.5 {
		t.Errorf("usage = %+v", r.Usage)
	}
	if out.Usage == nil || out.Usage.TotalTokens != 120 {
		t.Errorf("output usage = %+v", out.Usage)
	}
}

func TestSubagentFailedAndStoppedStatuses(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		orch := fakeChildOrch(t, `printf '{"type":"text_delta","delta":"half"}\n'; echo boom >&2; exit 3`)
		out, _ := subagentHandler(nil, orch, SubagentInput{Agent: "explore", Task: "go"}, nil)
		r := out.Results[0]
		if r.Status != StatusFailed || !strings.Contains(r.Error, "boom") {
			t.Errorf("status/error = %q / %q", r.Status, r.Error)
		}
	})
	t.Run("stopped by time limit", func(t *testing.T) {
		t.Setenv("PI_SUBAGENT_TIMEOUT_MS", "400")
		orch := fakeChildOrch(t, `printf '{"type":"text_delta","delta":"partial"}\n'; sleep 30`)
		out, _ := subagentHandler(nil, orch, SubagentInput{Agent: "explore", Task: "go"}, nil)
		r := out.Results[0]
		if r.Status != StatusStopped || r.Result != "partial" || r.Error == "" {
			t.Errorf("result = %+v, want stopped with partial text and the limit error", r)
		}
	})
}

func TestSubagentChainPreviousAndStopOnFailure(t *testing.T) {
	// The child echoes its prompt (the last argument), so step 2 shows what
	// {previous} expanded to.
	orch := fakeChildOrch(t, `
printf '{"type":"text_delta","delta":"echo:%s"}\n' "${@: -1}"
`)
	out, _ := subagentHandler(nil, orch, SubagentInput{Chain: []ChainItem{
		{Agent: "explore", Task: "one"},
		{Agent: "explore", Task: "two after {previous}"},
	}}, nil)
	if len(out.Results) != 2 || out.Results[1].Result != "echo:two after echo:one" {
		t.Fatalf("results = %+v", out.Results)
	}

	orch = fakeChildOrch(t, `exit 1`)
	out, _ = subagentHandler(nil, orch, SubagentInput{Chain: []ChainItem{
		{Agent: "explore", Task: "one"}, {Agent: "explore", Task: "two"},
	}}, nil)
	if len(out.Results) != 1 || out.Results[0].Status != StatusFailed {
		t.Errorf("chain must stop at the first non-answered step: %+v", out.Results)
	}
}

func TestSubagentParallelSumsUsage(t *testing.T) {
	orch := fakeChildOrch(t, `printf '{"type":"message_end","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}\n'`)
	out, _ := subagentHandler(nil, orch, SubagentInput{Tasks: []TaskItem{
		{Agent: "explore", Task: "a"}, {Agent: "explore", Task: "b"}, {Agent: "explore", Task: "c"},
	}}, nil)
	if out.Usage == nil || out.Usage.TotalTokens != 45 || out.Usage.InputTokens != 30 {
		t.Errorf("usage = %+v, want the three children summed", out.Usage)
	}
}

func TestSubagentExternalAgentsHaveNoUsage(t *testing.T) {
	// ACP and codex children emit no usage on message_end.
	var o stepOutcome
	o.status = StatusAnswered
	var sb strings.Builder
	o.collect(subagent.Event{Type: "message_end", StopReason: "end_turn"}, &sb)
	if r := o.toResult("claude", "id", "1s"); r.Usage != nil {
		t.Errorf("usage = %+v, want nil", r.Usage)
	}
}

// fakeState is an in-memory session.State.
type fakeState map[string]any

func (f fakeState) Get(k string) (any, error) {
	v, ok := f[k]
	if !ok {
		return nil, session.ErrStateKeyNotExist
	}
	return v, nil
}
func (f fakeState) Set(k string, v any) error { f[k] = v; return nil }
func (f fakeState) All() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		for k, v := range f {
			if !yield(k, v) {
				return
			}
		}
	}
}

type fakeHolder struct{ st fakeState }

func (h fakeHolder) State() session.State { return h.st }

func TestRecordChildUsageAccumulatesOnSession(t *testing.T) {
	h := fakeHolder{st: fakeState{}}
	results := []AgentResult{{Usage: &subagent.Usage{InputTokens: 4, TotalTokens: 6}}, {}}
	recordChildUsage(h, results)
	// A second call round-trips the stored value through JSON, as a reloaded
	// session would.
	raw, _ := json.Marshal(h.st[stateKeySubagentUsage])
	var back any
	_ = json.Unmarshal(raw, &back)
	h.st[stateKeySubagentUsage] = back
	recordChildUsage(h, results)

	var total subagent.Usage
	raw, _ = json.Marshal(h.st[stateKeySubagentUsage])
	_ = json.Unmarshal(raw, &total)
	if total.InputTokens != 8 || total.TotalTokens != 12 {
		t.Errorf("session total = %+v, want 8/12", total)
	}
	if recordChildUsage(h, []AgentResult{{}}) != nil {
		t.Error("no usage reported must return nil and leave the session alone")
	}
}

func TestSubagentToolNotRegisteredAtDepthLimit(t *testing.T) {
	orch := subagent.NewOrchestrator(defaultConfigPtr(), "", nil)
	t.Run("top level registers it", func(t *testing.T) {
		got, err := SubagentTools(orch, nil)
		if err != nil || len(got) != 1 {
			t.Fatalf("tools = %d, err = %v", len(got), err)
		}
	})
	t.Run("a depth-1 child does not", func(t *testing.T) {
		t.Setenv(subagent.EnvDepth, "1")
		got, err := SubagentTools(orch, nil)
		if err != nil || len(got) != 0 {
			t.Fatalf("tools = %d, err = %v, want none", len(got), err)
		}
	})
	t.Run("raising the limit lets depth 1 spawn", func(t *testing.T) {
		t.Setenv(subagent.EnvDepth, "1")
		t.Setenv(subagent.EnvMaxDepth, "2")
		got, _ := SubagentTools(orch, nil)
		if len(got) != 1 {
			t.Fatalf("tools = %d, want 1", len(got))
		}
	})
}

func TestSubagentChildGetsDepthAndParent(t *testing.T) {
	t.Setenv(subagent.EnvDepth, "0")
	orch := fakeChildOrch(t, `printf '{"type":"text_delta","delta":"depth=%s parent=%s"}\n' "$PI_SUBAGENT_DEPTH" "$PI_PARENT_SESSION"`)
	res := runSubagentStep(context.Background(), orch, nil,
		subagentStepMeta{PipelineID: "p", Mode: "single", Step: 1, Total: 1},
		"explore", "go", parentAttributionFor("parent-sess"), spillTarget{})
	if res.Result != "depth=1 parent=parent-sess" {
		t.Errorf("child saw %q", res.Result)
	}
}
