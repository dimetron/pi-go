package lsp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const strictServerEnv = "PI_STRICT_LSP_SERVER"

// TestStrictServerProcess is not a test: it is the server the tests below spawn
// by re-executing this binary.
func TestStrictServerProcess(t *testing.T) {
	if os.Getenv(strictServerEnv) != "1" {
		t.Skip("helper process")
	}
	serveStrict(os.Stdin, os.Stdout, os.Stderr)
	os.Exit(0)
}

// serveStrict is strict in the ways real servers are: it logs more than a pipe
// buffer to stderr, it ignores didChange for a document that is not open, and
// like ty it checks only files inside a workspace folder. An open document
// containing BROKEN gets one error.
func serveStrict(in io.Reader, out, logs io.Writer) {
	_, _ = logs.Write(bytes.Repeat([]byte("log line\n"), 40_000))
	r, open, folder := bufio.NewReader(in), map[string]bool{}, ""
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(out, "Content-Length: %d\r\n\r\n%s", len(b), b)
	}
	for {
		n, err := readFrameLength(r)
		if err != nil {
			return
		}
		body := make([]byte, max(n, 0))
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var m struct {
			ID     *int
			Method string
			Params struct {
				TextDocument   struct{ URI, Text string }
				ContentChanges []struct{ Text string }

				WorkspaceFolders []WorkspaceFolder
			}
		}
		_ = json.Unmarshal(body, &m)
		uri, text := m.Params.TextDocument.URI, m.Params.TextDocument.Text
		if len(m.Params.WorkspaceFolders) > 0 {
			folder = m.Params.WorkspaceFolders[0].URI + "/"
		}
		switch m.Method {
		case "textDocument/didOpen":
			open[uri] = true
		case "textDocument/didChange":
			if !open[uri] {
				continue
			}
			text = m.Params.ContentChanges[0].Text
		case "exit":
			return
		default:
			if m.ID != nil {
				send(map[string]any{"jsonrpc": "2.0", "id": *m.ID, "result": nil})
			}
			continue
		}
		diags := []Diagnostic{}
		if folder != "" && strings.HasPrefix(uri, folder) && strings.Contains(text, "BROKEN") {
			diags = append(diags, Diagnostic{Severity: SeverityError, Message: "broken"})
		}
		send(map[string]any{
			"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics",
			"params": PublishDiagnosticsParams{URI: uri, Diagnostics: diags},
		})
	}
}

// TestAfterEditHook_FileNotOpenedBefore: an edit must be diagnosed even when no
// LSP tool has opened the file. The hook used to send didChange alone, which
// servers ignore, so the error never reached the agent.
func TestAfterEditHook_FileNotOpenedBefore(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(strictServerEnv, "1")
	mgr := NewManager(&ManagerConfig{Languages: map[string]*LanguageConfig{"strict": {
		Command: exe, Args: []string{"-test.run=^TestStrictServerProcess$"},
		FileExtensions: []string{".strict"}, LanguageID: "strict",
	}}})
	t.Cleanup(mgr.Shutdown)

	// Reach the project through a symlink where the platform allows it: the
	// root and the file must still agree.
	dir := t.TempDir()
	if link := filepath.Join(t.TempDir(), "link"); os.Symlink(dir, link) == nil {
		dir = link
	}
	file := filepath.Join(dir, "a.strict")
	for _, step := range []struct {
		text string
		want bool
	}{{"fine", false}, {"BROKEN", true}, {"fine", false}} {
		if err := os.WriteFile(file, []byte(step.text), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := BuildLSPAfterToolCallback(mgr)(nil, &mockTool{name: "edit"}, nil, map[string]any{"path": file}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, got := res["lsp_diagnostics"]; got != step.want {
			t.Errorf("after writing %q: lsp_diagnostics present = %v, want %v", step.text, got, step.want)
		}
	}
}

// frameRecorder is a server's stdin that records the document versions sent.
type frameRecorder struct {
	mu       sync.Mutex
	versions []int
}

func (f *frameRecorder) Write(b []byte) (int, error) {
	if i := bytes.IndexByte(b, '{'); i >= 0 {
		var m struct {
			Params struct{ TextDocument struct{ Version int } }
		}
		if json.Unmarshal(b[i:], &m) == nil {
			f.mu.Lock()
			f.versions = append(f.versions, m.Params.TextDocument.Version)
			f.mu.Unlock()
		}
	}
	return len(b), nil
}

func (f *frameRecorder) Close() error { return nil }

// A server drops a change for a version older than the one it has, so versions
// must arrive in order, the one of didOpen first.
func TestServer_VersionsArriveInOrder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.strict")
	rec := &frameRecorder{}
	s := &Server{client: &Client{stdin: rec}, opened: map[string]int{}}

	if err := s.ensureOpen(file); err == nil {
		t.Fatal("opened a file that does not exist")
	}
	if err := os.WriteFile(file, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { _ = s.ensureOpen(file) })
		wg.Go(func() { _ = s.NotifyChange(file, "text") })
	}
	wg.Wait()
	for i, v := range rec.versions {
		if v != i+1 {
			t.Fatalf("versions sent: %v", rec.versions)
		}
	}
	if len(rec.versions) < 50 {
		t.Errorf("only %d messages sent", len(rec.versions))
	}
}
