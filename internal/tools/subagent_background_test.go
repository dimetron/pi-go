package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/subagent"
)

// gatedChild is a fake `pi --mode json` that records its own pid and that of a
// grandchild, blocks until the release file exists, then answers. The
// grandchild shares the child's process group.
func gatedChild(dir string) string {
	return `
echo $$ > ` + dir + `/pid.$$
sleep 300 >/dev/null 2>&1 &
echo $! > ` + dir + `/gpid.$$
while [ ! -f ` + dir + `/release ]; do sleep 0.05; done
kill $! 2>/dev/null
printf '{"type":"text_delta","delta":"background answer"}\n'
`
}

type collectSink struct {
	mu   sync.Mutex
	got  []BackgroundResult
	fail error
}

func (c *collectSink) DeliverBackground(r BackgroundResult) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail != nil {
		return c.fail
	}
	c.got = append(c.got, r)
	return nil
}

func (c *collectSink) results() []BackgroundResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]BackgroundResult(nil), c.got...)
}

func pidsIn(t *testing.T, dir, prefix string) []int {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, prefix+".*"))
	var pids []int
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			pids = append(pids, n)
		}
	}
	return pids
}

func waitPids(t *testing.T, dir string, want int) []int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		p := append(pidsIn(t, dir, "pid"), pidsIn(t, dir, "gpid")...)
		if len(p) >= 2*want {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatalf("children did not start: pids %v", p)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertGone(t *testing.T, pids []int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for _, pid := range pids {
		for {
			p, _ := os.FindProcess(pid)
			if p.Signal(syscall.Signal(0)) != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("process %d is still alive", pid)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func startBG(t *testing.T, orch *subagent.Orchestrator, reg *BackgroundRegistry) string {
	t.Helper()
	out, err := subagentHandlerWith(nil, orch, SubagentInput{Agent: "explore", Task: "dig", Background: true}, nil, reg)
	if err != nil {
		t.Fatal(err)
	}
	if out.Handle == "" || out.Mode != "background" {
		t.Fatalf("output = %+v", out)
	}
	return out.Handle
}

func TestBackground_ParentContinuesAndResultDeliveredOnce(t *testing.T) {
	dir := t.TempDir()
	orch := fakeChildOrch(t, gatedChild(dir))
	reg := NewBackgroundRegistry()
	sink := &collectSink{}
	reg.SetSink(sink)
	t.Cleanup(reg.Shutdown)

	begin := time.Now()
	handle := startBG(t, orch, reg)
	if time.Since(begin) > 5*time.Second {
		t.Fatalf("spawn blocked for %v", time.Since(begin))
	}
	waitPids(t, dir, 1)

	// The child is still running: the parent got its handle and carries on.
	if got := sink.results(); len(got) != 0 {
		t.Fatalf("delivered before the child finished: %v", got)
	}
	list, err := subagentHandlerWith(nil, orch, SubagentInput{Action: "list"}, nil, reg)
	if err != nil || len(list.Jobs) != 1 || list.Jobs[0].Status != "running" || list.Jobs[0].Handle != handle {
		t.Fatalf("list = %+v, %v", list, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := reg.WaitBackground(ctx); err != nil {
		t.Fatal(err)
	}
	got := sink.results()
	if len(got) != 1 {
		t.Fatalf("delivered %d results, want exactly 1", len(got))
	}
	if got[0].Handle != handle || got[0].Result.Status != StatusAnswered || got[0].Result.Result != "background answer" {
		t.Errorf("result = %+v", got[0])
	}
	// Shutdown after completion must not deliver again.
	reg.Shutdown()
	if n := len(sink.results()); n != 1 {
		t.Errorf("delivered %d after shutdown, want 1", n)
	}
}

func TestBackground_StopKillsProcessGroupAndDeliversNothing(t *testing.T) {
	dir := t.TempDir()
	orch := fakeChildOrch(t, gatedChild(dir))
	reg := NewBackgroundRegistry()
	sink := &collectSink{}
	reg.SetSink(sink)
	t.Cleanup(reg.Shutdown)

	handle := startBG(t, orch, reg)
	pids := waitPids(t, dir, 1)

	out, err := subagentHandlerWith(nil, orch, SubagentInput{Action: "stop", Handle: handle}, nil, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Jobs) != 1 || out.Jobs[0].Status != StatusStopped {
		t.Errorf("jobs after stop = %+v", out.Jobs)
	}
	assertGone(t, pids) // the child and its grandchild
	if got := sink.results(); len(got) != 0 {
		t.Errorf("a stopped run delivered %v", got)
	}
	if _, err := subagentHandlerWith(nil, orch, SubagentInput{Action: "stop", Handle: handle}, nil, reg); err == nil {
		t.Error("stopping a finished run should fail")
	}
}

func TestBackground_ShutdownKillsEveryChild(t *testing.T) {
	dir := t.TempDir()
	orch := fakeChildOrch(t, gatedChild(dir))
	reg := NewBackgroundRegistry()
	reg.SetSink(&collectSink{})

	startBG(t, orch, reg)
	startBG(t, orch, reg)
	pids := waitPids(t, dir, 2)

	reg.Shutdown()
	assertGone(t, pids)
	if reg.Running() != 0 {
		t.Errorf("running = %d after shutdown", reg.Running())
	}
	if _, err := reg.Start(orch, subagent.AgentInput{Type: "explore", Prompt: "x"}, "x", spillTarget{}, nil); !errors.Is(err, ErrBackgroundClosed) {
		t.Errorf("start after shutdown: %v", err)
	}
}

func TestBackground_WaitHonoursItsContext(t *testing.T) {
	dir := t.TempDir()
	orch := fakeChildOrch(t, gatedChild(dir))
	reg := NewBackgroundRegistry()
	reg.SetSink(&collectSink{})
	t.Cleanup(reg.Shutdown)
	startBG(t, orch, reg)
	waitPids(t, dir, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := reg.WaitBackground(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitBackground = %v, want deadline", err)
	}
}

func TestBackground_WithoutSinkFailsClearly(t *testing.T) {
	orch := fakeChildOrch(t, "true")
	in := SubagentInput{Agent: "explore", Task: "x", Background: true}

	if _, err := subagentHandlerWith(nil, orch, in, nil, nil); !errors.Is(err, ErrNoBackgroundSink) {
		t.Errorf("no registry: %v", err)
	}
	reg := NewBackgroundRegistry()
	t.Cleanup(reg.Shutdown)
	if _, err := subagentHandlerWith(nil, orch, in, nil, reg); !errors.Is(err, ErrNoBackgroundSink) {
		t.Errorf("registry without sink: %v", err)
	}
	if got := reg.List(); len(got) != 0 {
		t.Errorf("a refused run was recorded: %v", got)
	}
}

func TestBackground_HeldUntilNextPrompt(t *testing.T) {
	orch := fakeChildOrch(t, `printf '{"type":"text_delta","delta":"later"}\n'`)
	reg := NewBackgroundRegistry()
	reg.HoldResults()
	t.Cleanup(reg.Shutdown)
	startBG(t, orch, reg)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := reg.WaitBackground(ctx); err != nil {
		t.Fatal(err)
	}
	got := reg.DrainHeld()
	if len(got) != 1 || got[0].Result.Result != "later" {
		t.Fatalf("held = %+v", got)
	}
	if again := reg.DrainHeld(); len(again) != 0 {
		t.Errorf("drained twice: %v", again)
	}
}

func TestBackground_RefusedDeliveryIsHeldNotLost(t *testing.T) {
	orch := fakeChildOrch(t, `printf '{"type":"text_delta","delta":"kept"}\n'`)
	reg := NewBackgroundRegistry()
	reg.SetSink(&collectSink{fail: errors.New("session closed")})
	t.Cleanup(reg.Shutdown)
	startBG(t, orch, reg)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := reg.WaitBackground(ctx); err != nil {
		t.Fatal(err)
	}
	if got := reg.DrainHeld(); len(got) != 1 || got[0].Result.Result != "kept" {
		t.Fatalf("held = %+v", got)
	}
}

func TestBackground_RejectsNonSingleModeAndUnknownAction(t *testing.T) {
	orch := fakeChildOrch(t, "true")
	reg := NewBackgroundRegistry()
	reg.HoldResults()
	t.Cleanup(reg.Shutdown)
	if _, err := subagentHandlerWith(nil, orch, SubagentInput{Tasks: []TaskItem{{Agent: "explore", Task: "x"}}, Background: true}, nil, reg); err == nil {
		t.Error("background parallel should fail")
	}
	if _, err := subagentHandlerWith(nil, orch, SubagentInput{Action: "pause"}, nil, reg); err == nil {
		t.Error("unknown action should fail")
	}
	if _, err := subagentHandlerWith(nil, orch, SubagentInput{Action: "stop"}, nil, reg); err == nil {
		t.Error("stop without a handle should fail")
	}
}

func TestSubagentTruncationSpillsFullOutput(t *testing.T) {
	ctx, _ := spillSession(t)
	big := maxOutputBytes + 5000
	orch := fakeChildOrch(t, `big=$(head -c `+strconv.Itoa(big)+` /dev/zero | tr '\0' 'x')
printf '{"type":"text_delta","delta":"%s"}\n' "$big"`)

	out, err := subagentHandler(ctx, orch, SubagentInput{Agent: "explore", Task: "go"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := out.Results[0]
	if r.FullOutputPath == "" {
		t.Fatalf("no full_output_path; result %d bytes, status %s: %s", len(r.Result), r.Status, r.Error)
	}
	data, err := os.ReadFile(r.FullOutputPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != big || len(r.Result) >= big {
		t.Errorf("file %d bytes, result %d bytes, want file %d and a shorter result", len(data), len(r.Result), big)
	}
	if !strings.Contains(r.FullOutputPath, r.AgentID) {
		t.Errorf("path %q should be named for the agent %q", r.FullOutputPath, r.AgentID)
	}
}

func TestSubagentSmallOutputDoesNotSpill(t *testing.T) {
	ctx, _ := spillSession(t)
	orch := fakeChildOrch(t, `printf '{"type":"text_delta","delta":"short"}\n'`)
	out, _ := subagentHandler(ctx, orch, SubagentInput{Agent: "explore", Task: "go"}, nil)
	if out.Results[0].FullOutputPath != "" {
		t.Errorf("spilled a complete result: %q", out.Results[0].FullOutputPath)
	}
}
