package cli

import (
	"testing"

	adktool "google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/tools"
)

func TestRestrictTools(t *testing.T) {
	sb, err := tools.NewSandbox(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	sup := tools.NewBashSupervisor()
	t.Cleanup(sup.KillAll)
	core, err := tools.CoreTools(sb, tools.WithBashSupervisor(sup))
	if err != nil {
		t.Fatal(err)
	}
	toolsets := []adktool.Toolset{tools.NewA2AToolset(nil)}

	// No flag: nothing changes.
	gotCore, gotSets := restrictTools("", core, toolsets)
	if len(gotCore) != len(core) || len(gotSets) != len(toolsets) {
		t.Fatalf("empty --tools changed the tool set: %d/%d tools, %d/%d toolsets", len(gotCore), len(core), len(gotSets), len(toolsets))
	}

	// A read-only list: only those tools, and no external toolsets — an MCP
	// server's tools cannot be named by the list, so they are not allowed.
	gotCore, gotSets = restrictTools("read, grep", core, toolsets)
	if gotSets != nil {
		t.Errorf("toolsets survived a restricted run: %v", gotSets)
	}
	names := map[string]bool{}
	for _, tl := range gotCore {
		names[tl.Name()] = true
	}
	if len(names) != 2 || !names["read"] || !names[tools.SearchToolName()] {
		t.Errorf("tools = %v, want read and the search tool", names)
	}
}

// A bare port must bind loopback: pprof and the metrics endpoint have no
// authentication, and ":6060" answers on every interface.
func TestDebugListenAddr(t *testing.T) {
	for in, want := range map[string]string{
		"6060":         "127.0.0.1:6060",
		"0":            "127.0.0.1:0",
		"0.0.0.0:6060": "0.0.0.0:6060",
		":9464":        ":9464",
		"[::1]:6060":   "[::1]:6060",
	} {
		if got := debugListenAddr(in); got != want {
			t.Errorf("debugListenAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
