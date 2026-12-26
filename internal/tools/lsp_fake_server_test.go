package tools

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/lsp"
)

const fakeLSPEnv = "PI_FAKE_LSP_SERVER"

// TestFakeLSPServer is not a test: it is the language server the tests below
// spawn by re-executing this test binary. Without the env var it is a no-op.
// Running a real server in-process is what lets the handlers' success and
// server-error paths run in CI, where gopls and friends are not installed.
func TestFakeLSPServer(t *testing.T) {
	if os.Getenv(fakeLSPEnv) != "1" {
		t.Skip("helper process for the LSP handler tests")
	}
	serveFakeLSP(os.Stdin, os.Stdout)
	os.Exit(0)
}

func serveFakeLSP(in io.Reader, out io.Writer) {
	r := bufio.NewReader(in)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(out, "Content-Length: %d\r\n\r\n%s", len(b), b)
	}
	loc := map[string]any{
		"uri":   "file:///proj/target.fake",
		"range": map[string]any{"start": map[string]any{"line": 3, "character": 1}, "end": map[string]any{"line": 3, "character": 4}},
	}
	for {
		n := 0
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length: "); ok {
				n, _ = strconv.Atoi(v)
			}
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var msg struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &msg) != nil {
			continue
		}
		if msg.Method == "textDocument/didOpen" {
			var p struct {
				TextDocument struct{ URI string }
			}
			_ = json.Unmarshal(msg.Params, &p)
			send(map[string]any{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": map[string]any{
				"uri": p.TextDocument.URI,
				"diagnostics": []any{map[string]any{
					"range":    map[string]any{"start": map[string]any{"line": 1, "character": 2}, "end": map[string]any{"line": 1, "character": 5}},
					"severity": 1, "message": "boom", "source": "fake",
				}},
			}})
		}
		if msg.ID == nil {
			continue
		}
		// A request that names a file or query containing "FAILME" gets a JSON-RPC
		// error, so the handlers' server-failure branches run.
		if strings.Contains(string(msg.Params), "FAILME") && msg.Method != "initialize" {
			send(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "error": map[string]any{"code": -32000, "message": "fake failure"}})
			continue
		}
		var result any
		switch msg.Method {
		case "initialize":
			result = map[string]any{"capabilities": map[string]any{}}
		case "textDocument/definition", "textDocument/references":
			result = []any{loc, loc}
		case "textDocument/hover":
			result = map[string]any{"contents": map[string]any{"kind": "markdown", "value": "hover text"}}
		case "textDocument/documentSymbol":
			rng := map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": map[string]any{"line": 9, "character": 0}}
			result = []any{map[string]any{"name": "Outer", "kind": 12, "range": rng, "selectionRange": rng,
				"children": []any{map[string]any{"name": "inner", "kind": 13, "range": rng, "selectionRange": rng}}}}
		case "textDocument/codeAction":
			result = []any{map[string]any{"title": "Fix it", "kind": "quickfix", "isPreferred": true}}
		case "workspace/symbol":
			result = []any{map[string]any{"name": "Wsym", "kind": 12, "location": loc, "containerName": "pkg"}}
		}
		send(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": result})
	}
}

// fakeLSP returns a sandbox holding ok.fake and FAILME.fake and a manager whose
// only language server is the helper process above.
func fakeLSP(t *testing.T) (*lsp.Manager, *Sandbox, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	t.Setenv(fakeLSPEnv, "1")
	dir := t.TempDir()
	for _, n := range []string{"ok.fake", "FAILME.fake"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Disable the built-in servers so workspace/symbol, which takes "the first
	// available server", can only reach the fake one on any machine.
	mgr := lsp.NewManager(&lsp.ManagerConfig{Disabled: allLanguages(), Languages: map[string]*lsp.LanguageConfig{
		"fake": {
			Command:        exe,
			Args:           []string{"-test.run=^TestFakeLSPServer$"},
			FileExtensions: []string{".fake"},
			RootMarkers:    []string{"fake.root"},
			LanguageID:     "fake",
		},
	}})
	t.Cleanup(mgr.Shutdown)
	if !mgr.Available("fake") {
		t.Skip("test binary not usable as a language server")
	}
	return mgr, testSandbox(t, dir), dir
}

func TestLSPHandlers_AgainstServer(t *testing.T) {
	mgr, sb, dir := fakeLSP(t)
	ok := filepath.Join(dir, "ok.fake")
	pos := LSPPositionInput{File: "ok.fake", Line: 1, Column: 1}

	t.Run("definition and references", func(t *testing.T) {
		for name, fn := range map[string]func() (LSPLocationsOutput, error){
			"definition": func() (LSPLocationsOutput, error) { return lspDefinitionHandler(nil, mgr, sb, pos) },
			"references": func() (LSPLocationsOutput, error) { return lspReferencesHandler(nil, mgr, sb, pos) },
		} {
			out, err := fn()
			if err != nil || out.Error != "" || len(out.Locations) != 2 || out.Locations[0].Line != 3 {
				t.Errorf("%s: out=%+v err=%v", name, out, err)
			}
		}
	})
	t.Run("hover", func(t *testing.T) {
		out, _ := lspHoverHandler(nil, mgr, sb, pos)
		if out.Content != "hover text" {
			t.Errorf("hover = %+v", out)
		}
	})
	t.Run("symbols flatten children", func(t *testing.T) {
		out, _ := lspSymbolsHandler(nil, mgr, sb, LSPFileInput{File: "ok.fake"})
		if len(out.Symbols) != 2 || out.Symbols[0].Name != "Outer" || out.Symbols[1].Kind != "variable" || out.File != "ok.fake" {
			t.Errorf("symbols = %+v", out)
		}
	})
	t.Run("code actions", func(t *testing.T) {
		out, _ := lspCodeActionHandler(nil, mgr, sb, LSPCodeActionInput{File: "ok.fake"})
		if len(out.Actions) != 1 || !out.Actions[0].IsPreferred || out.Actions[0].Title != "Fix it" {
			t.Errorf("actions = %+v", out)
		}
	})
	t.Run("workspace symbols", func(t *testing.T) {
		out, _ := lspWorkspaceSymbolHandler(nil, mgr, sb, LSPWorkspaceSymbolInput{Query: "W"})
		if len(out.Symbols) != 1 || out.Symbols[0].Name != "Wsym" || out.Symbols[0].ContainerName != "pkg" {
			t.Errorf("workspace symbols = %+v", out)
		}
		bad, _ := lspWorkspaceSymbolHandler(nil, mgr, sb, LSPWorkspaceSymbolInput{Query: "FAILME"})
		if !strings.Contains(bad.Error, "fake failure") {
			t.Errorf("server error not surfaced: %+v", bad)
		}
	})
	t.Run("diagnostics from the pushed cache", func(t *testing.T) {
		deadline := time.Now().Add(5 * time.Second)
		for len(mgr.CachedDiagnostics(fileURI(ok))) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		out, _ := lspDiagnosticsHandler(nil, mgr, sb, LSPFileInput{File: "ok.fake"})
		if len(out.Diagnostics) != 1 || out.Diagnostics[0].Message != "boom" || !strings.Contains(out.LSPDiagnostics, "boom") {
			t.Errorf("diagnostics = %+v", out)
		}
	})
	t.Run("server errors reach the Error field", func(t *testing.T) {
		epos := LSPPositionInput{File: "FAILME.fake"}
		d, _ := lspDefinitionHandler(nil, mgr, sb, epos)
		r, _ := lspReferencesHandler(nil, mgr, sb, epos)
		h, _ := lspHoverHandler(nil, mgr, sb, epos)
		s, _ := lspSymbolsHandler(nil, mgr, sb, LSPFileInput{File: "FAILME.fake"})
		c, _ := lspCodeActionHandler(nil, mgr, sb, LSPCodeActionInput{File: "FAILME.fake"})
		for name, msg := range map[string]string{"definition": d.Error, "references": r.Error, "hover": h.Error, "symbols": s.Error, "code-action": c.Error} {
			if !strings.Contains(msg, "fake failure") {
				t.Errorf("%s: error = %q", name, msg)
			}
		}
	})
}

// Every constructor's closure must hand the sandbox to its handler; a tool built
// with the sandbox refuses an outside file and serves an inside one.
func TestLSPTools_ThroughToolInterface(t *testing.T) {
	mgr, sb, _ := fakeLSP(t)
	ts, err := LSPToolsFor(mgr, sb, LSPFull)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "o.fake")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tl := range ts {
		name := tl.Name()
		args := map[string]any{"file": "ok.fake", "line": 0, "column": 0, "startLine": 0, "startCol": 0, "endLine": 0, "endCol": 0, "query": "W"}
		got := runTool(t, tl, args)
		if e, _ := got["error"].(string); e != "" {
			t.Errorf("%s: inside file errored: %s", name, e)
		}
		if name == "lsp-workspace-symbol" {
			continue
		}
		args["file"] = outside
		got = runTool(t, tl, args)
		if e, _ := got["error"].(string); !strings.Contains(e, "outside sandbox") && !strings.Contains(e, "not accessible") && !strings.Contains(e, "escapes") {
			t.Errorf("%s: outside file not refused: %v", name, got)
		}
	}
}

func TestLSPConfineFile_EmptyName(t *testing.T) {
	sb := testSandbox(t, t.TempDir())
	if _, err := lspConfineFile(sb, ""); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("want a 'file is required' error, got %v", err)
	}
}
