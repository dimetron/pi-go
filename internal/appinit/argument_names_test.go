package appinit

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/permission"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/subagent"
)

func builtTool(t *testing.T, rt *Runtime, name string) tool.Tool {
	t.Helper()
	for _, tl := range rt.Tools {
		if tl.Name() == name {
			return tl
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}

// callTool does what ADK does with a call: the before-tool chain, then the tool
// on the same argument map.
func callTool(ctx context.Context, t *testing.T, rt *Runtime, name string, args map[string]any) map[string]any {
	t.Helper()
	tl, sctx := builtTool(t, rt, name), stubCtx{ctx: ctx}
	for _, b := range rt.BeforeTool {
		out, err := b(sctx, tl, args)
		if err != nil {
			t.Fatal(err)
		}
		if out != nil {
			return out
		}
	}
	return nil
}

// Every spelling the read tool accepts must meet the same rule.
func TestDenyHoldsForEverySpellingOfAnArgument(t *testing.T) {
	rt := buildWithRules(t, []permission.Rule{{EffectClass: permission.FSRead, Match: "secret.txt", Action: permission.Deny}}, nil)
	for _, key := range []string{"file_path", "path", "filePath", "file", "target_file", "File_Path", "FILE_PATH"} {
		args := map[string]any{key: "secret.txt"}
		if out := callTool(context.Background(), t, rt, "read", args); out["kind"] != "permission_denied" {
			t.Errorf("%s: the denied file was not refused: %v", key, out)
		}
		if out := callTool(context.Background(), t, rt, "read", map[string]any{key: "other.txt"}); out != nil {
			t.Errorf("%s: another file was refused: %v", key, out)
		}
	}
}

// A correctly spelled key wins over a variant of it.
func TestExactKeyWinsOverItsVariants(t *testing.T) {
	sb, sup := newSandboxAndSup(t)
	rt, err := Build(Options{Sandbox: sb, BashSup: sup, PermissionStore: filepath.Join(t.TempDir(), "p.json")})
	if err != nil {
		t.Fatal(err)
	}
	ls, ok := builtTool(t, rt, "ls").(interface{ NormalizeArgs(map[string]any) })
	if !ok {
		t.Fatal("built-in tools do not normalize their arguments")
	}
	args := map[string]any{"PATH": "sub", "path": "."}
	ls.NormalizeArgs(args)
	if len(args) != 1 || args["path"] != "." {
		t.Errorf("args = %v, want the exact key to win", args)
	}
}

func TestDenyHoldsInsideAnEncodedBatch(t *testing.T) {
	sb, sup := newSandboxAndSup(t)
	orch := subagent.NewOrchestrator(&config.Config{}, t.TempDir(), []subagent.AgentConfig{{Name: "task"}, {Name: "explore"}})
	t.Cleanup(orch.Shutdown)
	rt, err := Build(Options{
		Config:  config.Config{Permissions: []permission.Rule{{EffectClass: permission.Subagent, Match: "task", Action: permission.Deny}}},
		Sandbox: sb, BashSup: sup, Orchestrator: orch, PermissionStore: filepath.Join(t.TempDir(), "p.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Background.Shutdown)
	for name, args := range map[string]map[string]any{
		"top-level case": {"AGENT": "task", "task": "x"},
		"nested case":    {"tasks": []any{map[string]any{"Agent": "task", "task": "x"}}},
		"batch as text":  {"Tasks": `[{"AGENT":"task","task":"x"}]`},
	} {
		out := callTool(context.Background(), t, rt, "subagent", args)
		if msg, _ := out["error"].(string); !strings.Contains(msg, "blocked by") {
			t.Errorf("%s: %v", name, out)
		}
	}
}

// ADK keeps calling the tools of a batch after the turn is stopped.
func TestStoppedTurnRunsNoFurtherTool(t *testing.T) {
	ap := &fakeApprover{dec: permission.AllowOnce}
	rt := buildWithRules(t, []permission.Rule{{EffectClass: permission.FSWrite, Action: permission.Ask}}, ap)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if out := callTool(ctx, t, rt, "write", map[string]any{"file_path": "a", "content": "x"}); out["kind"] != "canceled" {
		t.Errorf("a write started after the turn was stopped: %v", out)
	}
	if len(ap.asked) != 0 {
		t.Error("the user was asked about a call that cannot run")
	}
}

func TestWildcardToolListsCanWrite(t *testing.T) {
	orch := subagent.NewOrchestrator(&config.Config{}, t.TempDir(), []subagent.AgentConfig{
		{Name: "star", Tools: []string{"*"}}, {Name: "bash", Tools: []string{"read", "ba*"}},
		{Name: "lsp", Tools: []string{"read", "lsp-*"}},
	})
	t.Cleanup(orch.Shutdown)
	for name, want := range map[string]run.Effect{"star": run.Mutates, "bash": run.Mutates, "lsp": run.ReadOnly} {
		if got := SubagentEffects(orch)("subagent", map[string]any{"agent": name, "task": "x"}); got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
}
