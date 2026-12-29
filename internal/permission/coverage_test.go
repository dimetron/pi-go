package permission

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/testenv"
)

func TestWildMatch(t *testing.T) {
	tests := []struct {
		pat, s string
		want   bool
	}{
		{"git push*", "git push origin main", true},
		{"git push*", "git pull", false},
		{"*", "", true},
		{"a?c", "abc", true},
		{"a?c", "ac", false},
		{`a\*c`, "a*c", true},
		{`a\*c`, "abc", false},
		{"*foo*bar", "xxfooyybar", true},
		{"*foo*bar", "xxfooyybaz", false},
		{"abc**", "abc", true},
		{"abc", "abcd", false},
	}
	for _, tt := range tests {
		if got := wildMatch(tt.pat, tt.s); got != tt.want {
			t.Errorf("wildMatch(%q, %q) = %v, want %v", tt.pat, tt.s, got, tt.want)
		}
	}
}

// What escapeWild and escapePath produce matches exactly the subject they came
// from and nothing a wildcard would also catch.
func TestEscapedSubjectsMatchOnlyThemselves(t *testing.T) {
	for _, s := range []string{`a*b`, `q?x`, `back\slash`, "plain"} {
		if !wildMatch(escapeWild(s), s) {
			t.Errorf("escapeWild(%q) does not match itself", s)
		}
	}
	if wildMatch(escapeWild("a*b"), "aXXb") {
		t.Error("an escaped star still acts as a wildcard")
	}
	p := newPolicy(t, Options{})
	for _, s := range []string{"/x/n[1]*.md", `/x/a?b`, "/x/plain"} {
		r := Rule{Tool: "write", Match: escapePath(s), Action: Allow}
		c := p.compile(r)
		if !c.matches(s, true) {
			t.Errorf("escapePath(%q) = %q does not match itself", s, r.Match)
		}
	}
}

func TestPathPatternsAnchorAndExpand(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)
	cwd := t.TempDir()
	no := false
	p := newPolicy(t, Options{Cwd: cwd, FoldCase: &no, UserRules: []Rule{
		rule(FSWrite, "~/secrets/**", Deny),
		rule(FSWrite, "build/*.o", Deny),
	}})
	if got := verdict(t, p, "write", map[string]any{"file_path": filepath.Join(home, "secrets", "k", "key")}); got != Deny {
		t.Errorf("~ pattern: got %s", got)
	}
	if got := verdict(t, p, "write", map[string]any{"file_path": "build/x.o"}); got != Deny {
		t.Errorf("cwd-relative pattern: got %s", got)
	}
	if got := verdict(t, p, "write", map[string]any{"file_path": "other/build/x.o"}); got != Allow {
		t.Errorf("a cwd-anchored pattern leaked to a nested dir: got %s", got)
	}
	if got := verdict(t, p, "write", map[string]any{"file_path": "~/secrets/z"}); got != Deny {
		t.Errorf("~ in the argument: got %s", got)
	}
}

func TestPolicyDefaultsCwdAndFolding(t *testing.T) {
	p, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if p.cwd == "" || !strings.EqualFold(filepath.Base(p.cwd), filepath.Base(wd)) {
		t.Errorf("cwd = %q, want the process directory %q", p.cwd, wd)
	}
}

// A store that cannot be read or written costs the user a repeated question,
// never a wrong answer and never a refused call they had just approved.
func TestUnusableStoreDegradesToAsking(t *testing.T) {
	dir := t.TempDir()
	var logged []string
	logf := func(f string, a ...any) { logged = append(logged, f) }

	// A directory where the file should be: reading it fails.
	asDir := filepath.Join(dir, "permissions.json")
	if err := os.Mkdir(asDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := newPolicy(t, Options{StorePath: asDir, Logf: logf})
	if len(logged) == 0 || len(p.stored) != 0 {
		t.Errorf("unreadable store: logged=%v stored=%d", logged, len(p.stored))
	}

	// A parent that is a file: saving fails after an "always".
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	logged = nil
	ap := &fakeApprover{dec: AllowAlways}
	p = newPolicy(t, Options{
		UserRules: []Rule{rule(Exec, "*", Ask)}, Approver: ap,
		StorePath: filepath.Join(blocker, "sub", "permissions.json"), Logf: logf,
	})
	if r := p.Check(context.Background(), "bash", map[string]any{"command": "make"}); r != "" {
		t.Fatalf("an approved call was refused because the store failed: %q", r)
	}
	if len(logged) == 0 {
		t.Error("the failed save was not logged")
	}
	// Still remembered for this session.
	if r := p.Check(context.Background(), "bash", map[string]any{"command": "make"}); r != "" || ap.calls.Load() != 1 {
		t.Errorf("second call: reason=%q approver calls=%d", r, ap.calls.Load())
	}
}

func TestDenyAndRefusalReasonsNameTheRule(t *testing.T) {
	p := newPolicy(t, Options{
		UserRules: []Rule{
			rule(Exec, "rm *", Deny),
			{Tool: "write", Match: "locked.txt", Action: Deny},
			rule(Net, "", Ask),
		},
		Approver: &fakeApprover{dec: DenyOnce},
	})
	got := p.Check(context.Background(), "bash", map[string]any{"command": "rm -rf x"})
	if !strings.Contains(got, "blocked by a user rule") || !strings.Contains(got, `exec "rm *" -> deny`) {
		t.Errorf("class rule reason = %q", got)
	}
	got = p.Check(context.Background(), "write", map[string]any{"file_path": "locked.txt"})
	if !strings.Contains(got, "tool write") || !strings.Contains(got, "Do not retry") {
		t.Errorf("tool rule reason = %q", got)
	}
	got = p.Check(context.Background(), "fetch_docs", map[string]any{"url": "https://x.test"})
	if !strings.Contains(got, "the user refused") {
		t.Errorf("refusal reason = %q", got)
	}
}
