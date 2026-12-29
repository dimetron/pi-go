package appinit

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/permission"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/subagent"
)

type fakeApprover struct {
	mu    sync.Mutex
	asked []permission.Request
	dec   permission.Decision
}

func (f *fakeApprover) Approve(_ context.Context, r permission.Request) (permission.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, r)
	return f.dec, nil
}

func buildWithRules(t *testing.T, rules []permission.Rule, ap permission.Approver) *Runtime {
	t.Helper()
	sb, sup := newSandboxAndSup(t)
	rt, err := Build(Options{
		Config:          config.Config{Permissions: rules},
		Provider:        "anthropic",
		Sandbox:         sb,
		BashSup:         sup,
		Approver:        ap,
		PermissionStore: filepath.Join(t.TempDir(), "permissions.json"),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return rt
}

// runBefore runs the chain the way ADK does: in order, stopping at the first
// callback that returns a result.
func runBefore(t *testing.T, rt *Runtime, tool string, args map[string]any) map[string]any {
	t.Helper()
	ctx := stubCtx{ctx: context.Background()}
	for _, b := range rt.BeforeTool {
		out, err := b(ctx, &namedToolStub{name: tool}, args)
		if err != nil {
			t.Fatal(err)
		}
		if out != nil {
			return out
		}
	}
	return nil
}

func TestBuild_PermissionDenyStopsCall(t *testing.T) {
	rt := buildWithRules(t, []permission.Rule{{EffectClass: permission.Exec, Match: "git push*", Action: permission.Deny}}, nil)
	out := runBefore(t, rt, "bash", map[string]any{"command": "git push origin main"})
	if out == nil || out["kind"] != "permission_denied" {
		t.Fatalf("deny rule did not stop the call: %v", out)
	}
	if out := runBefore(t, rt, "bash", map[string]any{"command": "ls"}); out != nil {
		t.Errorf("unmatched call was stopped: %v", out)
	}
}

func TestBuild_AskUsesApproverAndNilApproverDenies(t *testing.T) {
	ask := []permission.Rule{{EffectClass: permission.Exec, Action: permission.Ask}}
	args := map[string]any{"command": "make"}

	ap := &fakeApprover{dec: permission.AllowOnce}
	if out := runBefore(t, buildWithRules(t, ask, ap), "bash", args); out != nil {
		t.Errorf("approved call was stopped: %v", out)
	}
	if len(ap.asked) != 1 || ap.asked[0].Subject != "make" {
		t.Errorf("approver asked %+v", ap.asked)
	}

	out := runBefore(t, buildWithRules(t, ask, nil), "bash", args)
	if out == nil || out["kind"] != "permission_denied" {
		t.Errorf("ask without an approver must deny, got %v", out)
	}
}

func TestBuild_MalformedRuleFailsStartup(t *testing.T) {
	sb, sup := newSandboxAndSup(t)
	_, err := Build(Options{
		Config:  config.Config{Permissions: []permission.Rule{{EffectClass: "fs-wrte", Action: permission.Deny}}},
		Sandbox: sb, BashSup: sup,
		PermissionStore: filepath.Join(t.TempDir(), "p.json"),
	})
	if err == nil || !strings.Contains(err.Error(), "invalid permissions config") || !strings.Contains(err.Error(), "fs-wrte") {
		t.Fatalf("want a clear startup error naming the rule, got %v", err)
	}
}

// Permission is last: a user hook that refuses a call wins before the policy is
// consulted, and the policy sees the arguments the hooks left.
func TestBuild_PermissionIsLastBeforeTool(t *testing.T) {
	sb, _ := newSandboxAndSup(t)
	called := false
	cb := BuildCallbacks(CallbackOptions{Provider: "x", Sandbox: sb})
	n := len(cb.BeforeTool)
	cb = BuildCallbacks(CallbackOptions{Provider: "x", Sandbox: sb, Permission: nopBefore(&called)})
	if len(cb.BeforeTool) != n+1 {
		t.Fatalf("permission not appended: %d vs %d", len(cb.BeforeTool), n)
	}
	_, _ = cb.BeforeTool[len(cb.BeforeTool)-1](stubCtx{ctx: context.Background()}, &namedToolStub{name: "read"}, nil)
	if !called {
		t.Error("the last before-tool callback is not the permission one")
	}
}

func TestBuild_BackgroundRegistryOnlyWithOrchestrator(t *testing.T) {
	sb, sup := newSandboxAndSup(t)
	rt, err := Build(Options{Sandbox: sb, BashSup: sup, PermissionStore: filepath.Join(t.TempDir(), "p.json")})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Background != nil {
		t.Error("registry created without an orchestrator")
	}
	orch := subagent.NewOrchestrator(&config.Config{}, t.TempDir(), nil)
	t.Cleanup(orch.Shutdown)
	rt, err = Build(Options{Sandbox: sb, BashSup: sup, Orchestrator: orch, PermissionStore: filepath.Join(t.TempDir(), "p.json")})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Background == nil {
		t.Fatal("no registry with an orchestrator")
	}
	t.Cleanup(rt.Background.Shutdown)
	if !toolNames(rt.Tools)["subagent"] {
		t.Error("subagent tool missing")
	}
}

func TestSubagentEffects(t *testing.T) {
	orch := subagent.NewOrchestrator(&config.Config{}, t.TempDir(), []subagent.AgentConfig{
		{Name: "reader", Tools: []string{"read", "grep"}},
		{Name: "writer", Tools: []string{"read", "write"}},
		{Name: "all"},
		{Name: "tree", Worktree: true},
	})
	t.Cleanup(orch.Shutdown)
	eff := SubagentEffects(orch)
	tasks := func(names ...string) map[string]any {
		var l []any
		for _, n := range names {
			l = append(l, map[string]any{"agent": n, "task": "x"})
		}
		return map[string]any{"tasks": l}
	}
	cases := []struct {
		name string
		tool string
		args map[string]any
		want run.Effect
	}{
		{"read-only agent", "subagent", map[string]any{"agent": "reader", "task": "x"}, run.ReadOnly},
		{"writer", "subagent", map[string]any{"agent": "writer", "task": "x"}, run.Mutates},
		{"no tool list", "subagent", map[string]any{"agent": "all", "task": "x"}, run.Mutates},
		{"worktree", "subagent", map[string]any{"agent": "tree", "task": "x"}, run.ReadOnly},
		{"unknown agent", "subagent", map[string]any{"agent": "claude", "task": "x"}, run.Mutates},
		{"base creates worktree", "subagent", map[string]any{"agent": "all", "task": "x", "base": "main"}, run.ReadOnly},
		{"parallel all readers", "subagent", tasks("reader", "tree"), run.ReadOnly},
		{"parallel one writer", "subagent", tasks("reader", "writer"), run.Mutates},
		{"list", "subagent", map[string]any{"action": "list"}, run.ReadOnly},
		{"stop", "subagent", map[string]any{"action": "stop", "handle": "all"}, run.ReadOnly},
		{"other tool", "read", nil, run.ReadOnly},
		{"other tool mutates", "write", nil, run.Mutates},
	}
	for _, c := range cases {
		if got := eff(c.tool, c.args); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func nopBefore(called *bool) llmagent.BeforeToolCallback {
	return func(agent.Context, tool.Tool, map[string]any) (map[string]any, error) {
		*called = true
		return nil, nil
	}
}
