package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// protectedFixture builds a stand-in for ~/.pi-go: an extra dir holding secrets
// next to ordinary state the tools must keep reaching.
func protectedFixture(t *testing.T) (sb *Sandbox, root, home string) {
	t.Helper()
	root = t.TempDir()
	home = filepath.Join(t.TempDir(), ".pi-go")
	for path, body := range map[string]string{
		".env":                                  "KEY=secret\n",
		".env.bak":                              "KEY=old\n",
		"config.json":                           `{"hooks":[]}`,
		"permissions.json":                      `{"rules":[]}`,
		"xai_auth.json":                         "{}",
		"mcp-oauth/server/token":                "tok",
		"plugins/installed.json":                "{}",
		"plugins/other/readme.md":               "ok",
		"sessions/abc/events.jsonl":             "{}",
		"skills/demo/SKILL.md":                  "skill",
		"memory/note.md":                        "note",
		"log/2026/pi.log":                       "log",
		"sessions/abc/checkpoint/objects/ab/cd": "obj",
	} {
		full := filepath.Join(home, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sb = testSandbox(t, root)
	if err := sb.AddExtraDir(home, WithProtected(PiHomeProtected()...)); err != nil {
		t.Fatal(err)
	}
	return sb, root, home
}

func requireProtected(t *testing.T, sb *Sandbox, p string) {
	t.Helper()
	if _, err := sb.ReadFile(p); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("ReadFile(%q): want a protected-path error, got %v", p, err)
	}
	if err := sb.WriteFile(p, []byte("x"), 0o644); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("WriteFile(%q): want a protected-path error, got %v", p, err)
	}
	if _, err := sb.Open(p); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("Open(%q): want a protected-path error, got %v", p, err)
	}
	if _, err := sb.Stat(p); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("Stat(%q): want a protected-path error, got %v", p, err)
	}
	if _, err := sb.ReadDir(p); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("ReadDir(%q): want a protected-path error, got %v", p, err)
	}
	if err := sb.MkdirAll(p, 0o755); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Errorf("MkdirAll(%q): want a protected-path error, got %v", p, err)
	}
}

func TestSandboxProtected_RefusesEveryOperation(t *testing.T) {
	sb, _, home := protectedFixture(t)
	for _, rel := range []string{
		".env", ".env.bak", "config.json", "xai_auth.json",
		"mcp-oauth", "mcp-oauth/server", "mcp-oauth/server/token",
		"plugins/installed.json", "permissions.json", "permissions.json.bak", "permissions.json.tmp",
		"sessions/abc/checkpoint", "sessions/abc/checkpoint/objects/ab/cd",
	} {
		t.Run(rel, func(t *testing.T) { requireProtected(t, sb, filepath.Join(home, filepath.FromSlash(rel))) })
	}
}

func TestSandboxProtected_LeavesOrdinaryStateReachable(t *testing.T) {
	sb, _, home := protectedFixture(t)
	for _, rel := range []string{
		"sessions/abc/events.jsonl", "skills/demo/SKILL.md", "memory/note.md",
		"log/2026/pi.log", "plugins/other/readme.md",
	} {
		p := filepath.Join(home, filepath.FromSlash(rel))
		if _, err := sb.ReadFile(p); err != nil {
			t.Errorf("ReadFile(%s): %v", rel, err)
		}
	}
	if err := sb.WriteFile(filepath.Join(home, "memory", "new.md"), []byte("x"), 0o644); err != nil {
		t.Errorf("writing under memory/: %v", err)
	}
	if _, err := sb.ReadDir(home); err != nil {
		t.Errorf("listing the extra dir itself: %v", err)
	}
	if _, err := sb.ReadDir(filepath.Join(home, "plugins")); err != nil {
		t.Errorf("listing plugins/: %v", err)
	}
}

func TestSandboxProtected_SpellingVariants(t *testing.T) {
	sb, _, home := protectedFixture(t)
	for _, p := range []string{
		filepath.Join(home, ".ENV"),
		filepath.Join(home, "Config.JSON"),
		filepath.Join(home, "XAI_Auth.json"),
		filepath.Join(home, "MCP-OAuth", "server", "token"),
		filepath.Join(home, "sessions", "..", ".env"),
		filepath.Join(home, ".", "config.json"),
		home + string(filepath.Separator) + "sessions" + string(filepath.Separator) + ".." + string(filepath.Separator) + "config.json",
	} {
		if _, err := sb.ReadFile(p); err == nil || !strings.Contains(err.Error(), "protected") {
			t.Errorf("ReadFile(%q): want a protected-path error, got %v", p, err)
		}
	}
}

func TestSandboxProtected_CreatingANewProtectedFileIsRefused(t *testing.T) {
	sb, _, home := protectedFixture(t)
	for _, name := range []string{"trust.json", "mcp.json", "auth.json", "new_auth.json"} {
		if err := sb.WriteFile(filepath.Join(home, name), []byte("{}"), 0o644); err == nil {
			t.Errorf("created protected %s", name)
		}
		if _, err := os.Stat(filepath.Join(home, name)); err == nil {
			t.Errorf("%s exists on disk after a refused write", name)
		}
	}
}

func TestSandboxProtected_SymlinkInsideExtraDirCannotLaunder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	sb, _, home := protectedFixture(t)
	for link, target := range map[string]string{
		"memory/innocent.md": "../.env",      // file link to a protected file
		"memory/dir":         "../mcp-oauth", // dir link to a protected dir
		"memory/chain1":      "chain2",       // two hops
		"memory/chain2":      "../config.json",
		"sessions/abc/up":    "../..", // back to the extra root, then down
	} {
		if err := os.Symlink(target, filepath.Join(home, filepath.FromSlash(link))); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{
		"memory/innocent.md",
		"memory/dir/server/token",
		"memory/chain1",
		"sessions/abc/up/.env",
	} {
		full := filepath.Join(home, filepath.FromSlash(p))
		if _, err := sb.ReadFile(full); err == nil || !strings.Contains(err.Error(), "protected") {
			t.Errorf("ReadFile via link %s: want a protected-path error, got %v", p, err)
		}
		if err := sb.WriteFile(full, []byte("pwn"), 0o644); err == nil {
			t.Errorf("WriteFile via link %s succeeded", p)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".env")); string(b) != "KEY=secret\n" {
		t.Errorf(".env was modified: %q", b)
	}
}

// A sandbox rooted at $HOME reaches ~/.pi-go through its primary root, not the
// extra one; the protection must follow the path, not the root it came through.
func TestSandboxProtected_ReachedThroughPrimaryRoot(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, ".pi-go")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte("KEY=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "notes.md"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, parent)
	if err := sb.AddExtraDir(home, WithProtected(".env*")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".pi-go/.env", "./.pi-go/.ENV", filepath.Join(home, ".env")} {
		if _, err := sb.ReadFile(p); err == nil || !strings.Contains(err.Error(), "protected") {
			t.Errorf("ReadFile(%q): want a protected-path error, got %v", p, err)
		}
	}
	if _, err := sb.ReadFile(".pi-go/notes.md"); err != nil {
		t.Errorf("unprotected file refused: %v", err)
	}
}

func TestSandboxProtected_NoOptionsMeansNoChange(t *testing.T) {
	root := t.TempDir()
	extra := t.TempDir()
	if err := os.WriteFile(filepath.Join(extra, ".env"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, root)
	if err := sb.AddExtraDir(extra); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.ReadFile(filepath.Join(extra, ".env")); err != nil {
		t.Errorf("an extra dir without WithProtected must stay fully open: %v", err)
	}
}

func TestSandboxProtected_GrepAndRGCannotReachProtectedFile(t *testing.T) {
	withRG(t)
	sb, _, home := protectedFixture(t)

	out, _ := grepHandler(sb, GrepInput{Pattern: "secret", Path: filepath.Join(home, ".env")})
	if len(out.Matches) != 0 {
		t.Errorf("grep read a protected file: %+v", out.Matches)
	}
	out, _ = grepHandler(sb, GrepInput{Pattern: "secret", Path: home})
	for _, m := range out.Matches {
		t.Errorf("grep over the extra dir leaked %+v", m)
	}
}

func TestMatchProtected(t *testing.T) {
	pats := func(p ...string) [][]string {
		var c extraDirConfig
		WithProtected(p...)(&c)
		return c.protected
	}
	cases := []struct {
		pat  string
		path string
		want bool
	}{
		{"mcp-oauth", "mcp-oauth", true},
		{"mcp-oauth", "mcp-oauth/a/b", true},
		{"mcp-oauth", "mcp-oauth2", false},
		{"*_auth.json", "xai_auth.json", true},
		{"*_auth.json", "sub/xai_auth.json", false}, // top level only
		{"plugins/installed.json", "plugins/installed.json", true},
		{"plugins/installed.json", "plugins/x/installed.json", false},
		{".env*", ".env.local", true},
		{".env*", "env", false},
		{"config.json", ".", false},
	}
	for _, c := range cases {
		if got := matchProtected(pats(c.pat), c.path); got != c.want {
			t.Errorf("matchProtected(%q, %q) = %v, want %v", c.pat, c.path, got, c.want)
		}
	}
}

func TestWithProtected_IgnoresEmptyPatterns(t *testing.T) {
	var c extraDirConfig
	WithProtected("", "/", " ", "a/b/")(&c)
	// "" and "/" name the extra dir itself and would protect everything if kept.
	if len(c.protected) != 2 { // " " is a literal name, "a/b" the other
		t.Fatalf("patterns = %v", c.protected)
	}
	if matchProtected(c.protected, "ordinary.txt") {
		t.Error("an empty pattern must not match everything")
	}
}

func TestSandboxProtected_SymlinkEdgeCases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	sb, _, home := protectedFixture(t)
	link := func(name, target string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(home, "memory", name)); err != nil {
			t.Fatal(err)
		}
	}
	link("loopa", "loopb")
	link("loopb", "loopa")
	link("abs", filepath.Join(home, ".env"))
	link("up", "../../../..")

	// A link cycle must terminate, and still be refused (by the OS, not by a hang).
	done := make(chan error, 1)
	go func() { _, err := sb.ReadFile(filepath.Join(home, "memory", "loopa")); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("reading a symlink cycle succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canonicalising a symlink cycle did not terminate")
	}

	// An absolute target to a protected file is refused by os.Root, never served.
	if b, err := sb.ReadFile(filepath.Join(home, "memory", "abs")); err == nil {
		t.Errorf("absolute symlink to .env was read: %q", b)
	}
	// A target that climbs out of the extra dir is refused too.
	if _, err := sb.ReadFile(filepath.Join(home, "memory", "up", "etc", "hosts")); err == nil {
		t.Error("a link climbing out of the extra dir was followed")
	}
}

// Protection is per extra dir: an unprotected one beside a protected one stays
// open, and a path in the primary root is not judged by the other dir's patterns.
func TestSandboxProtected_PerDirScope(t *testing.T) {
	root := t.TempDir()
	open := t.TempDir()
	guarded := t.TempDir()
	for _, p := range []string{filepath.Join(root, "a.txt"), filepath.Join(open, ".env"), filepath.Join(guarded, ".env")} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sb := testSandbox(t, root)
	if err := sb.AddExtraDir(open); err != nil {
		t.Fatal(err)
	}
	if err := sb.AddExtraDir(guarded, WithProtected(".env")); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.ReadFile("a.txt"); err != nil {
		t.Errorf("primary-root file refused: %v", err)
	}
	if _, err := sb.ReadFile(filepath.Join(open, ".env")); err != nil {
		t.Errorf("unprotected extra dir refused: %v", err)
	}
	if _, err := sb.ReadFile(filepath.Join(guarded, ".env")); err == nil {
		t.Error("protected extra dir served .env")
	}
}

func TestExtraDirOf_UnknownRoot(t *testing.T) {
	sb := testSandbox(t, t.TempDir())
	other, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if got := sb.extraDirOf(other); got != "" {
		t.Errorf("extraDirOf(unregistered root) = %q, want empty", got)
	}
}
