package permission

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
)

func rule(class Class, match string, a Action) Rule {
	return Rule{EffectClass: class, Match: match, Action: a}
}

func newPolicy(t *testing.T, o Options) *Policy {
	t.Helper()
	if o.Cwd == "" {
		o.Cwd = t.TempDir()
	}
	p, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func verdict(t *testing.T, p *Policy, name string, args map[string]any) Action {
	t.Helper()
	v, err := p.Evaluate(name, args)
	if err != nil {
		t.Fatal(err)
	}
	return v.Action
}

func TestEvaluateTable(t *testing.T) {
	tests := []struct {
		name string
		user []Rule
		proj []Rule
		tool string
		args map[string]any
		want Action
	}{
		{"default allows", nil, nil, "bash", map[string]any{"command": "ls"}, Allow},
		{"write rule covers write", []Rule{rule(FSWrite, "**/.env*", Deny)}, nil, "write", map[string]any{"file_path": "app/.env.local"}, Deny},
		{"write rule covers edit", []Rule{rule(FSWrite, "**/.env*", Deny)}, nil, "edit", map[string]any{"file_path": "app/.env"}, Deny},
		{"write rule leaves read", []Rule{rule(FSWrite, "**/.env*", Deny)}, nil, "read", map[string]any{"file_path": "app/.env"}, Allow},
		{"write rule leaves other files", []Rule{rule(FSWrite, "**/.env*", Deny)}, nil, "edit", map[string]any{"file_path": "app/main.go"}, Allow},
		{"relative pattern anchors to cwd", []Rule{rule(FSWrite, "secrets/*", Deny)}, nil, "write", map[string]any{"file_path": "secrets/a/b.txt"}, Deny},
		{"relative pattern is not floating", []Rule{rule(FSWrite, "secrets/*", Deny)}, nil, "write", map[string]any{"file_path": "x/secrets/a"}, Allow},
		{"traversal is cleaned", []Rule{rule(FSWrite, "secrets/*", Deny)}, nil, "write", map[string]any{"file_path": "docs/../../" + "{base}" + "/secrets/k"}, Deny},
		{"traversal inside cwd", []Rule{rule(FSWrite, "secrets/*", Deny)}, nil, "write", map[string]any{"file_path": "a/b/../../secrets/k"}, Deny},
		{"tool rule", []Rule{{Tool: "edit", Action: Ask}}, nil, "write", map[string]any{"file_path": "a"}, Allow},
		{"tool rule hits", []Rule{{Tool: "edit", Action: Ask}}, nil, "edit", map[string]any{"file_path": "a"}, Ask},
		{"last match wins", []Rule{rule(Exec, "git *", Deny), rule(Exec, "git status*", Allow)}, nil, "bash", map[string]any{"command": "git status"}, Allow},
		{"exec ask", []Rule{rule(Exec, "git push*", Ask)}, nil, "bash", map[string]any{"command": "git push origin main"}, Ask},
		{"compound command hits piece", []Rule{rule(Exec, "git push*", Ask)}, nil, "bash", map[string]any{"command": "git status && git push -f"}, Ask},
		{"allow does not cover a compound tail", []Rule{rule(Exec, "*", Ask), rule(Exec, "git status*", Allow)}, nil, "bash", map[string]any{"command": "git status; rm -rf x"}, Ask},
		{"net rule", []Rule{rule(Net, "", Deny)}, nil, "web_search", map[string]any{"query": "x"}, Deny},
		{"subagent rule", []Rule{rule(Subagent, "reviewer", Deny)}, nil, "subagent", map[string]any{"agent": "reviewer"}, Deny},
		{"unknown tool has no class", []Rule{rule(Exec, "", Deny)}, nil, "mcp_thing", nil, Allow},
		{"unknown tool by name", []Rule{{Tool: "mcp_thing", Action: Deny}}, nil, "mcp_thing", nil, Deny},
		{"user deny beats project allow", []Rule{rule(Exec, "rm *", Deny)}, []Rule{rule(Exec, "rm *", Allow)}, "bash", map[string]any{"command": "rm -rf x"}, Deny},
		{"project deny beats user allow", []Rule{rule(Exec, "rm *", Allow)}, []Rule{rule(Exec, "rm *", Deny)}, "bash", map[string]any{"command": "rm x"}, Deny},
		{"project ask beats user allow", []Rule{rule(Exec, "*", Allow)}, []Rule{rule(Exec, "make*", Ask)}, "bash", map[string]any{"command": "make"}, Ask},
		{"project allow beats user ask", []Rule{rule(Exec, "*", Ask)}, []Rule{rule(Exec, "make*", Allow)}, "bash", map[string]any{"command": "make"}, Allow},
		{"no project rules", []Rule{rule(Exec, "rm *", Deny)}, nil, "bash", map[string]any{"command": "rm x"}, Deny},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			for k, v := range tc.args {
				if s, ok := v.(string); ok {
					tc.args[k] = strings.ReplaceAll(s, "{base}", filepath.Base(cwd))
				}
			}
			if tc.name == "traversal is cleaned" {
				tc.args["file_path"] = filepath.Join(cwd, "docs", "..", "secrets", "k")
			}
			p := newPolicy(t, Options{Cwd: cwd, UserRules: tc.user, ProjectRules: tc.proj})
			if got := verdict(t, p, tc.tool, tc.args); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestSymlinkedPathIsResolved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows CI")
	}
	root := t.TempDir()
	secret := filepath.Join(root, "secret")
	work := filepath.Join(root, "work")
	for _, d := range []string{secret, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(secret, "key"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(secret, "key"), filepath.Join(work, "keylink")); err != nil {
		t.Fatal(err)
	}
	// The rule is written with the real location; the model uses the link.
	p := newPolicy(t, Options{Cwd: work, UserRules: []Rule{rule(FSWrite, filepath.Join(secret, "**"), Deny)}})
	for _, f := range []string{"link/key", "link/not-yet-created.txt", "keylink", "link/new/dir/file"} {
		if got := verdict(t, p, "write", map[string]any{"file_path": f}); got != Deny {
			t.Errorf("write %s through a symlink: got %s, want deny", f, got)
		}
	}
	// And the other way round: a rule written with the link path covers the target.
	p = newPolicy(t, Options{Cwd: work, UserRules: []Rule{rule(FSWrite, "link/**", Deny)}})
	if got := verdict(t, p, "edit", map[string]any{"file_path": filepath.Join(secret, "key")}); got != Deny {
		t.Errorf("rule written via the link missed the real path: %s", got)
	}
	if got := verdict(t, p, "edit", map[string]any{"file_path": "ok.txt"}); got != Allow {
		t.Errorf("unrelated file: %s", got)
	}
}

func TestCaseFolding(t *testing.T) {
	yes, no := true, false
	r := []Rule{rule(FSWrite, "**/.ENV", Deny)}
	folded := newPolicy(t, Options{UserRules: r, FoldCase: &yes})
	if got := verdict(t, folded, "write", map[string]any{"file_path": "a/.env"}); got != Deny {
		t.Errorf("case-insensitive: got %s", got)
	}
	exact := newPolicy(t, Options{UserRules: r, FoldCase: &no})
	if got := verdict(t, exact, "write", map[string]any{"file_path": "a/.env"}); got != Allow {
		t.Errorf("case-sensitive: got %s", got)
	}
}

func TestNilApproverDenies(t *testing.T) {
	p := newPolicy(t, Options{UserRules: []Rule{rule(Exec, "git push*", Ask)}})
	reason := p.Check(context.Background(), "bash", map[string]any{"command": "git push"})
	if !strings.Contains(reason, "no approver") {
		t.Errorf("reason = %q", reason)
	}
}

func TestMalformedArgumentDenies(t *testing.T) {
	p := newPolicy(t, Options{})
	if p.Check(context.Background(), "write", map[string]any{"file_path": 42}) == "" {
		t.Error("a non-string path must not slip past path rules")
	}
}

type fakeApprover struct {
	dec      Decision
	calls    atomic.Int32
	inflight atomic.Int32
	maxSeen  atomic.Int32
	delay    time.Duration
	block    chan struct{}
}

func (f *fakeApprover) Approve(ctx context.Context, _ Request) (Decision, error) {
	f.calls.Add(1)
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		m := f.maxSeen.Load()
		if n <= m || f.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return DenyOnce, ctx.Err()
		}
	}
	time.Sleep(f.delay)
	return f.dec, nil
}

func TestConcurrentAskIsOneAtATime(t *testing.T) {
	ap := &fakeApprover{dec: AllowOnce, delay: 5 * time.Millisecond}
	p := newPolicy(t, Options{UserRules: []Rule{rule(Exec, "*", Ask)}, Approver: ap})
	var wg sync.WaitGroup
	var denied atomic.Int32
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p.Check(context.Background(), "bash", map[string]any{"command": "cmd " + string(rune('a'+i))}) != "" {
				denied.Add(1)
			}
		}()
	}
	wg.Wait()
	if ap.maxSeen.Load() != 1 {
		t.Errorf("approver saw %d questions at once, want 1", ap.maxSeen.Load())
	}
	if ap.calls.Load() != 16 || denied.Load() != 0 {
		t.Errorf("calls=%d denied=%d", ap.calls.Load(), denied.Load())
	}
}

func TestAskCancelWhileWaiting(t *testing.T) {
	ap := &fakeApprover{dec: AllowOnce, block: make(chan struct{})}
	p := newPolicy(t, Options{UserRules: []Rule{rule(Exec, "*", Ask)}, Approver: ap})
	first := make(chan string, 1)
	go func() { first <- p.Check(context.Background(), "bash", map[string]any{"command": "one"}) }()
	for ap.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	second := make(chan string, 1)
	go func() { second <- p.Check(ctx, "bash", map[string]any{"command": "two"}) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case r := <-second:
		if r == "" {
			t.Error("a canceled waiter must be refused")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting call did not return after cancel")
	}
	if ap.calls.Load() != 1 {
		t.Errorf("the canceled call reached the approver")
	}
	close(ap.block)
	if r := <-first; r != "" {
		t.Errorf("first call: %q", r)
	}
}

func TestApproverErrorAndRefusalDeny(t *testing.T) {
	p := newPolicy(t, Options{UserRules: []Rule{rule(Exec, "*", Ask)}, Approver: &fakeApprover{dec: DenyOnce}})
	if r := p.Check(context.Background(), "bash", map[string]any{"command": "x"}); !strings.Contains(r, "refused") {
		t.Errorf("reason = %q", r)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p = newPolicy(t, Options{UserRules: []Rule{rule(Exec, "*", Ask)}, Approver: &fakeApprover{dec: AllowOnce}})
	if p.Check(ctx, "bash", map[string]any{"command": "x"}) == "" {
		t.Error("canceled context must deny")
	}
}

func TestAlwaysIsPersistedAndReloaded(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "home", ".pi-go", "permissions.json")
	cwd := t.TempDir()
	ap := &fakeApprover{dec: AllowAlways}
	opts := Options{Cwd: cwd, UserRules: []Rule{rule(FSWrite, "**", Ask)}, Approver: ap, StorePath: store}
	p := newPolicy(t, opts)
	args := map[string]any{"file_path": "notes[1]*.md"}
	if r := p.Check(context.Background(), "write", args); r != "" {
		t.Fatal(r)
	}
	if r := p.Check(context.Background(), "write", args); r != "" || ap.calls.Load() != 1 {
		t.Errorf("second call: reason=%q calls=%d", r, ap.calls.Load())
	}
	// Exact subject only: another file and another tool still ask.
	if verdict(t, p, "write", map[string]any{"file_path": "notes1x.md"}) != Ask {
		t.Error("always on one file leaked to another")
	}
	if verdict(t, p, "edit", args) != Ask {
		t.Error("always on write leaked to edit")
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(store)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(store))
	if len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}

	// A new session reads it back.
	ap2 := &fakeApprover{dec: DenyOnce}
	opts.Approver = ap2
	p2 := newPolicy(t, opts)
	if r := p2.Check(context.Background(), "write", args); r != "" || ap2.calls.Load() != 0 {
		t.Errorf("reloaded: reason=%q calls=%d", r, ap2.calls.Load())
	}
}

func TestConfiguredDenyOutranksSavedAlways(t *testing.T) {
	store := filepath.Join(t.TempDir(), "permissions.json")
	body := `{"version":1,"rules":[{"tool":"bash","match":"rm -rf x","action":"allow"}]}`
	if err := os.WriteFile(store, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	p := newPolicy(t, Options{StorePath: store, UserRules: []Rule{rule(Exec, "rm *", Deny)}})
	if verdict(t, p, "bash", map[string]any{"command": "rm -rf x"}) != Deny {
		t.Error("a saved answer overrode a configured deny")
	}
}

func TestStoreIgnoresDamageAndHandEditedDenies(t *testing.T) {
	store := filepath.Join(t.TempDir(), "permissions.json")
	var logged []string
	opts := Options{StorePath: store, Logf: func(f string, a ...any) { logged = append(logged, f) }}
	if err := os.WriteFile(store, []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := newPolicy(t, opts)
	if len(logged) == 0 || len(p.stored) != 0 {
		t.Errorf("damaged file: logged=%v stored=%d", logged, len(p.stored))
	}
	body := `{"version":1,"rules":[{"tool":"bash","action":"deny"},{"tool":"bash","action":"allow","bogus":1}]}`
	if err := os.WriteFile(store, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if p = newPolicy(t, opts); len(p.stored) != 0 {
		t.Errorf("stored = %+v", p.stored)
	}
}

func TestNewRejectsBadRules(t *testing.T) {
	for name, r := range map[string]Rule{
		"both":     {EffectClass: Exec, Tool: "bash", Action: Deny},
		"neither":  {Action: Deny},
		"class":    {EffectClass: "fs", Action: Deny},
		"action":   {EffectClass: Exec, Action: "block"},
		"noaction": {EffectClass: Exec},
	} {
		if _, err := New(Options{UserRules: []Rule{r}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := New(Options{ProjectRules: []Rule{r}}); err == nil {
			t.Errorf("%s (project): accepted", name)
		}
	}
	var r Rule
	if err := json.Unmarshal([]byte(`{"effect_class":"exec","matches":"x","action":"deny"}`), &r); err == nil {
		t.Error("unknown field accepted")
	}
}

type fakeTool struct {
	tool.Tool
	name string
}

func (f fakeTool) Name() string { return f.name }

type fakeCtx struct {
	agent.Context
	ctx context.Context
}

func (f fakeCtx) Done() <-chan struct{}       { return f.ctx.Done() }
func (f fakeCtx) Err() error                  { return f.ctx.Err() }
func (f fakeCtx) Deadline() (time.Time, bool) { return f.ctx.Deadline() }
func (f fakeCtx) Value(k any) any             { return f.ctx.Value(k) }

func TestBeforeToolCallbackReturnsReason(t *testing.T) {
	p := newPolicy(t, Options{UserRules: []Rule{rule(FSWrite, "**/.env*", Deny)}})
	cb := p.BeforeToolCallback()
	ctx := fakeCtx{ctx: context.Background()}

	res, err := cb(ctx, fakeTool{name: "edit"}, map[string]any{"file_path": "x/.env"})
	if err != nil || res == nil {
		t.Fatalf("res=%v err=%v", res, err)
	}
	msg, _ := res["error"].(string)
	if !strings.Contains(msg, "permission denied") || !strings.Contains(msg, ".env") || res["kind"] != "permission_denied" || res["retryable"] != false {
		t.Errorf("result = %v", res)
	}
	if res, err = cb(ctx, fakeTool{name: "edit"}, map[string]any{"file_path": "x/main.go"}); res != nil || err != nil {
		t.Errorf("allowed call returned %v, %v", res, err)
	}
}
