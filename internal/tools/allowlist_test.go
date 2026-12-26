package tools

import (
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/subagent"
)

func allowedCoreToolNames(t *testing.T, raw string) map[string]bool {
	t.Helper()
	sb := testSandbox(t, t.TempDir())
	sup := NewBashSupervisor()
	t.Cleanup(sup.KillAll)
	all, err := CoreTools(sb, WithBashSupervisor(sup))
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := BashControlTools(sup)
	if err != nil {
		t.Fatal(err)
	}
	all = append(all, ctl...)

	list, restricted := ParseToolAllowlist(raw)
	if !restricted {
		t.Fatalf("ParseToolAllowlist(%q) reported no restriction", raw)
	}
	names := map[string]bool{}
	for _, tl := range FilterTools(all, list) {
		names[tl.Name()] = true
	}
	return names
}

func TestParseToolAllowlistEmptyMeansUnrestricted(t *testing.T) {
	for _, raw := range []string{"", " ", ",", " , "} {
		if _, restricted := ParseToolAllowlist(raw); restricted {
			t.Errorf("ParseToolAllowlist(%q) restricted; an empty list must not", raw)
		}
	}
}

func TestFilterToolsKeepsOnlyListed(t *testing.T) {
	got := allowedCoreToolNames(t, "read, find")
	if len(got) != 2 || !got["read"] || !got["find"] {
		t.Fatalf("tools = %v, want exactly read and find", got)
	}
}

// The search tool registers as "ripgrep" or "grep" depending on the host; an
// agent definition that says "grep" must get it either way.
func TestAllowlistGrepNamesTheSearchTool(t *testing.T) {
	for _, spelled := range []string{"grep", "ripgrep"} {
		got := allowedCoreToolNames(t, spelled)
		if !got[SearchToolName()] || len(got) != 1 {
			t.Errorf("allow-list %q gave %v, want only %q", spelled, got, SearchToolName())
		}
	}
}

func TestAllowlistBashBringsItsControlTools(t *testing.T) {
	got := allowedCoreToolNames(t, "bash")
	for _, want := range []string{"bash", "bash_kill", "bash_wait"} {
		if !got[want] {
			t.Errorf("allow-list \"bash\" lacks %q: %v", want, got)
		}
	}
	// The reverse must not hold: nothing else implies bash.
	if got := allowedCoreToolNames(t, "read, grep, find, ls, tree"); got["bash"] || got["bash_kill"] {
		t.Errorf("a list without bash still allowed it: %v", got)
	}
}

func TestAllowlistNoneAllowsNothing(t *testing.T) {
	for _, raw := range []string{"none", "[]"} {
		if got := allowedCoreToolNames(t, raw); len(got) != 0 {
			t.Errorf("allow-list %q kept %v", raw, got)
		}
	}
}

func TestAllowlistPrefixPattern(t *testing.T) {
	list, _ := ParseToolAllowlist("read, lsp-*")
	for name, want := range map[string]bool{
		"lsp-hover": true, "lsp-diagnostics": true, "read": true,
		"lsp": false, "bash": false, "write": false,
	} {
		if got := list.Allows(name); got != want {
			t.Errorf("Allows(%q) = %v, want %v", name, got, want)
		}
	}
}

// Every bundled agent whose definition leaves out bash, write and edit is
// described as read-only. That has to be true of the tools it is given, not
// just of what its prompt asks for.
func TestBundledReadOnlyAgentsGetNoWriteOrExecTools(t *testing.T) {
	agents, err := subagent.LoadBundledAgents()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, a := range agents {
		declared := strings.Join(a.Tools, ",")
		if len(a.Tools) == 0 {
			continue
		}
		declaresWrite := false
		for _, name := range a.Tools {
			if name == "bash" || name == "write" || name == "edit" {
				declaresWrite = true
			}
		}
		if declaresWrite {
			continue
		}
		checked++
		got := allowedCoreToolNames(t, declared)
		for _, forbidden := range []string{"bash", "bash_kill", "bash_wait", "write", "edit", "subagent", "read_image", "web_search"} {
			if got[forbidden] {
				t.Errorf("agent %q (tools: %s) is given %q", a.Name, declared, forbidden)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no read-only bundled agent was checked; the test proves nothing")
	}
}
