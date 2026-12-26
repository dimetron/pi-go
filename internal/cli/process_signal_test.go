//go:build !windows

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests run the real pi binary against a fake Ollama server whose model
// calls `bash "sleep <marker>"` and then waits for the result forever. They
// check what no in-process test can: that a signal to pi leaves no descendant
// behind (a process that dies by an unhandled SIGTERM runs no cleanup, and its
// children are re-parented to PID 1).

var buildPi = syncOnce(func(t *testing.T) string {
	t.Helper()
	// HOME here is TestMain's temporary one, so the binary is removed with it.
	bin := filepath.Join(os.Getenv("HOME"), "pi-signal-test")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/pi")
	build.Env = append(os.Environ(), "HOME="+realHome, "USERPROFILE="+realUserProfile)
	out, err := build.CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
})

// syncOnce memoizes a build across the subtests.
func syncOnce(f func(*testing.T) string) func(*testing.T) string {
	var path string
	return func(t *testing.T) string {
		if path == "" {
			path = f(t)
		}
		return path
	}
}

// fakeOllama answers every chat request of a model that has not yet seen a tool
// result with a call to run, and every later one by hanging. A request that
// advertises the subagent tool and whose prompt says "delegate" calls the
// subagent tool instead (foreground, or background when bg is set).
func fakeOllama(t *testing.T, sleepMarker string, bg bool) *httptest.Server {
	t.Helper()
	call := func(name string, args map[string]any) string {
		b, _ := json.Marshal(map[string]any{
			"model": "fake", "created_at": time.Now().Format(time.RFC3339Nano), "done": true, "done_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
				map[string]any{"function": map[string]any{"name": name, "arguments": args}},
			}},
		})
		return string(b) + "\n"
	}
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
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		hasSub, sawTool, delegate := false, false, false
		for _, tl := range req.Tools {
			hasSub = hasSub || tl.Function.Name == "subagent"
		}
		for _, m := range req.Messages {
			sawTool = sawTool || m.Role == "tool"
			delegate = delegate || (m.Role == "user" && strings.Contains(m.Content, "delegate"))
		}
		if sawTool {
			<-r.Context().Done() // the sleep never finishes within the test
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		if hasSub && delegate {
			args := map[string]any{"agent": "task", "task": "run the sleep"}
			if bg {
				args["background"] = true
			}
			_, _ = io.WriteString(w, call("subagent", args))
			return
		}
		_, _ = io.WriteString(w, call("bash", map[string]any{"command": "sleep " + sleepMarker}))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// pids returns the pids of processes whose command line contains marker.
func pids(marker string) []string {
	out, _ := exec.Command("pgrep", "-f", marker).Output()
	return strings.Fields(string(out))
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func startPi(t *testing.T, srv *httptest.Server, marker string, args ...string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not available")
	}
	bin := buildPi(t)
	work := t.TempDir()
	home := t.TempDir()
	cmd := exec.Command(bin, append([]string{"--model", "ollama/fake", "--url", srv.URL, "--memory-off"}, args...)...)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "PI_TRUST_PROJECT=1", "OLLAMA_HOST="+srv.URL, "NO_COLOR=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = exec.Command("pkill", "-9", "-f", marker).Run()
	})
	return cmd, stdin
}

func waitExit(t *testing.T, cmd *exec.Cmd, d time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatal("pi did not exit after the signal")
	}
}

func TestSignalLeavesNoDescendants(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the pi binary")
	}
	cases := []struct {
		name   string
		sig    syscall.Signal
		args   []string
		prompt string
		bg     bool
	}{
		{"print SIGTERM", syscall.SIGTERM, []string{"--mode", "print", "go"}, "", false},
		{"print SIGHUP", syscall.SIGHUP, []string{"--mode", "print", "go"}, "", false},
		{"print SIGINT", syscall.SIGINT, []string{"--mode", "print", "go"}, "", false},
		{"rpc SIGTERM", syscall.SIGTERM, []string{"--mode", "rpc"}, `{"type":"prompt","id":"1","message":"go"}` + "\n", false},
		{"subagent print SIGTERM", syscall.SIGTERM, []string{"--mode", "print", "delegate"}, "", false},
		{"background subagent print SIGINT", syscall.SIGINT, []string{"--mode", "print", "delegate"}, "", true},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			marker := fmt.Sprintf("%d.%d", 7000+os.Getpid()%1000, i)
			srv := fakeOllama(t, marker, c.bg)
			cmd, stdin := startPi(t, srv, marker, c.args...)
			if c.prompt != "" {
				_, _ = io.WriteString(stdin, c.prompt)
			}
			waitFor(t, "the bash tool to start sleeping", 60*time.Second, func() bool { return len(pids("sleep "+marker)) > 0 })
			_ = cmd.Process.Signal(c.sig)
			waitExit(t, cmd, 30*time.Second)
			waitFor(t, fmt.Sprintf("the sleep (%v) to be killed", pids("sleep "+marker)), 15*time.Second,
				func() bool { return len(pids("sleep "+marker)) == 0 })
		})
	}
}

// A background subagent started in print mode delivers its result to the model
// as a follow-up turn, and the run waits for it: the command, not a hand-wired
// session, is what is under test.
func TestPrintModeDeliversBackgroundResult(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the pi binary")
	}
	reply := func(content string, calls ...map[string]any) string {
		msg := map[string]any{"role": "assistant", "content": content}
		if len(calls) > 0 {
			msg["tool_calls"] = []any{map[string]any{"function": calls[0]}}
		}
		b, _ := json.Marshal(map[string]any{"model": "fake", "created_at": time.Now().Format(time.RFC3339Nano),
			"done": true, "done_reason": "stop", "message": msg})
		return string(b) + "\n"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			_, _ = io.WriteString(w, `{"models":[]}`)
			return
		}
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		hasSub, sawTool, sawResult := false, false, false
		for _, tl := range req.Tools {
			hasSub = hasSub || tl.Function.Name == "subagent"
		}
		for _, m := range req.Messages {
			sawTool = sawTool || m.Role == "tool"
			sawResult = sawResult || (m.Role == "user" && strings.Contains(m.Content, "Background subagent finished") && strings.Contains(m.Content, "child-says-hi"))
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		switch {
		case !hasSub: // the child pi
			_, _ = io.WriteString(w, reply("child-says-hi"))
		case sawResult:
			_, _ = io.WriteString(w, reply("PARENT-GOT-THE-RESULT"))
		case sawTool:
			time.Sleep(2 * time.Second) // keep the turn short; the child answers meanwhile
			_, _ = io.WriteString(w, reply("started it"))
		default:
			_, _ = io.WriteString(w, reply("", map[string]any{"name": "subagent",
				"arguments": map[string]any{"agent": "task", "task": "say hi", "background": true}}))
		}
	}))
	t.Cleanup(srv.Close)

	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not available")
	}
	bin := buildPi(t)
	c := exec.Command(bin, "--model", "ollama/fake", "--url", srv.URL, "--memory-off", "--mode", "print", "--background-timeout", "60s", "delegate")
	c.Dir = t.TempDir()
	home := t.TempDir()
	c.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "PI_TRUST_PROJECT=1", "OLLAMA_HOST="+srv.URL, "NO_COLOR=1")
	b, err := c.Output()
	if err != nil {
		t.Fatalf("pi exited with %v\nstdout: %s", err, b)
	}
	if !strings.Contains(string(b), "PARENT-GOT-THE-RESULT") {
		t.Errorf("the model never saw the background result; stdout:\n%s", b)
	}
}
