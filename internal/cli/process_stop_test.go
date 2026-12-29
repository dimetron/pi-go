//go:build !windows

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

// These tests extend process_signal_test.go to the two ways a run ends without
// a signal: rpc stdin reaching EOF, and the user stopping a turn in the TUI.
// Each runs the real binary against fakeOllama and checks that the bash tool's
// `sleep` does not outlive what stopped it.

// fakeOllamaBackgrounding answers a model that has not yet seen a tool result
// with `bash "sleep <marker>"` and a one-second timeout, which moves the sleep
// to the bash supervisor's background, and every later request with a final
// answer. The turn therefore ends on its own while the sleep is still running:
// only the supervisor's KillAll stands between it and an orphan.
func fakeOllamaBackgrounding(t *testing.T, sleepMarker string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/chat":
		case "/api/tags":
			_, _ = io.WriteString(w, `{"models":[{"name":"fake","model":"fake"}]}`)
			return
		default:
			_, _ = io.WriteString(w, `{}`)
			return
		}
		var req struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		sawTool := false
		for _, m := range req.Messages {
			sawTool = sawTool || m.Role == "tool"
		}
		msg := map[string]any{"role": "assistant", "content": "done"}
		if !sawTool {
			msg = map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "bash",
					"arguments": map[string]any{"command": "sleep " + sleepMarker, "timeout": 1}}},
			}}
		}
		b, _ := json.Marshal(map[string]any{"model": "fake", "created_at": time.Now().Format(time.RFC3339Nano),
			"done": true, "done_reason": "stop", "message": msg})
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, string(b)+"\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A client that writes its prompt and closes the pipe gets the turn finished
// and then the server's exit. A command the turn left running in the bash
// supervisor's background must not outlive that exit.
func TestRPCStdinEOFLeavesNoDescendants(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the pi binary")
	}
	marker := fmt.Sprintf("%d.91", 7000+os.Getpid()%1000)
	srv := fakeOllamaBackgrounding(t, marker)
	cmd, stdin := startPi(t, srv, marker, "--mode", "rpc")
	_, _ = io.WriteString(stdin, `{"type":"prompt","id":"1","message":"go"}`+"\n")
	_ = stdin.Close()
	waitFor(t, "the sleep to be started", 60*time.Second, func() bool { return len(pids("sleep "+marker)) > 0 })
	waitExit(t, cmd, 60*time.Second)
	waitFor(t, fmt.Sprintf("the backgrounded sleep (%v) to be killed", pids("sleep "+marker)), 15*time.Second,
		func() bool { return len(pids("sleep "+marker)) == 0 })
}

// safeBuf is a bytes.Buffer the pty reader and the test can share.
type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *safeBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// Esc twice in the TUI stops the running turn: the sleep dies, the TUI stays up.
func TestTUIStopLeavesNoDescendants(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the pi binary")
	}
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not available")
	}
	marker := fmt.Sprintf("%d.92", 7000+os.Getpid()%1000)
	srv := fakeOllama(t, marker, false)
	cmd := tuiCommand(t, srv)
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	out := &safeBuf{}
	go func() { _, _ = io.Copy(out, ptmx) }()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("screen output:\n%q", out.String())
		}
		_ = ptmx.Close()
		_ = cmd.Process.Kill()
		_ = exec.Command("pkill", "-9", "-f", marker).Run()
	})

	waitFor(t, "the TUI prompt", 60*time.Second, func() bool { return bytes.Contains([]byte(out.String()), []byte("esc")) || len(out.String()) > 200 })
	time.Sleep(time.Second)
	_, _ = ptmx.WriteString("go")
	time.Sleep(200 * time.Millisecond)
	_, _ = ptmx.WriteString("\r")
	waitFor(t, "the bash tool to start sleeping", 60*time.Second, func() bool { return len(pids("sleep "+marker)) > 0 })

	// The first Esc only arms the interrupt; the second, within two seconds,
	// stops the turn.
	_, _ = ptmx.WriteString("\x1b")
	time.Sleep(400 * time.Millisecond)
	_, _ = ptmx.WriteString("\x1b")
	waitFor(t, fmt.Sprintf("the sleep (%v) to be killed by Stop", pids("sleep "+marker)), 15*time.Second,
		func() bool { return len(pids("sleep "+marker)) == 0 })
	if cmd.ProcessState != nil {
		t.Fatalf("the TUI exited on Stop:\n%s", out.String())
	}
}

func tuiCommand(t *testing.T, srv *httptest.Server) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(buildPi(t), "--model", "ollama/fake", "--url", srv.URL, "--memory-off")
	cmd.Dir = t.TempDir()
	home := t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "PI_TRUST_PROJECT=1",
		"OLLAMA_HOST="+srv.URL, "TERM=xterm-256color")
	return cmd
}
