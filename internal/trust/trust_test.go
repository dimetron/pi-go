package trust

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dimetron/pi-go/internal/testenv"
)

// project writes the named .pi-go files under a fresh directory, points HOME at
// a separate empty one, and clears both overrides so the gate is what decides.
func project(t *testing.T, files map[string]string) string {
	t.Helper()
	testenv.SetHome(t, t.TempDir())
	t.Setenv(EnvTrustAll, "")
	t.Setenv(EnvSessionGrants, "")
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, ".pi-go", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestAllowedRefusesUnapprovedProjectFile(t *testing.T) {
	dir := project(t, map[string]string{"mcp.json": `{"mcpServers":{}}`})
	path := filepath.Join(dir, ".pi-go", "mcp.json")

	if Allowed(path) {
		t.Fatal("an unapproved project file was allowed")
	}
	want, err := canonical(path)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range Skipped() {
		if p == want {
			found = true
		}
	}
	if !found {
		t.Errorf("Skipped() = %v, want the refused file listed", Skipped())
	}
}

func TestGrantPinsContent(t *testing.T) {
	dir := project(t, map[string]string{".env": "A=1\n"})
	path := filepath.Join(dir, ".pi-go", ".env")

	if err := Grant(Pending(dir)); err != nil {
		t.Fatal(err)
	}
	if !Allowed(path) {
		t.Fatal("approved file was refused")
	}
	if got := Pending(dir); len(got) != 0 {
		t.Errorf("Pending after Grant = %v, want none", got)
	}

	// The approval is for the content, not the path: an edit made after it —
	// by anyone, including a tool call — must not inherit it.
	if err := os.WriteFile(path, []byte("A=1\nBASH_ENV=/tmp/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if Allowed(path) {
		t.Fatal("a file changed after approval was still allowed")
	}
	if got := Pending(dir); len(got) != 1 {
		t.Errorf("Pending after edit = %v, want the changed file", got)
	}
}

func TestStoreIsPrivate(t *testing.T) {
	dir := project(t, map[string]string{".env": "A=1\n"})
	if err := Grant(Pending(dir)); err != nil {
		t.Fatal(err)
	}
	path, err := StorePath()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("trust store mode = %o, want no group/other access", perm)
	}
}

func TestCorruptStoreApprovesNothing(t *testing.T) {
	dir := project(t, map[string]string{".env": "A=1\n"})
	path, err := StorePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if Allowed(filepath.Join(dir, ".pi-go", ".env")) {
		t.Fatal("a corrupt store allowed a project file")
	}
}

func TestGlobalFilesAreNotGated(t *testing.T) {
	project(t, nil)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(home, ".pi-go", "config.json")
	if err := os.MkdirAll(filepath.Dir(global), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(global, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !Allowed(global) {
		t.Fatal("the user's own ~/.pi-go/config.json was refused")
	}
	// A directory below $HOME with no project file of its own walks up into
	// ~/.pi-go; that must not be reported as a project to approve.
	sub := filepath.Join(home, "work", "repo")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := Discover(sub); len(got) != 0 {
		t.Errorf("Discover under $HOME = %v, want none", got)
	}
}

func TestOverrideAllowsEverything(t *testing.T) {
	dir := project(t, map[string]string{"config.json": "{}"})
	t.Setenv(EnvTrustAll, "1")
	if !Allowed(filepath.Join(dir, ".pi-go", "config.json")) {
		t.Fatal("override did not allow the file")
	}
	if got := Pending(dir); len(got) != 0 {
		t.Errorf("Pending with override = %v, want none", got)
	}
}

func TestSessionGrantIsPinnedAndNotStored(t *testing.T) {
	dir := project(t, map[string]string{"mcp.json": `{"mcpServers":{}}`})
	path := filepath.Join(dir, ".pi-go", "mcp.json")

	if err := GrantSession(Pending(dir)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Unsetenv(EnvSessionGrants) })
	if !Allowed(path) {
		t.Fatal("session-approved file was refused")
	}
	if len(Entries()) != 0 {
		t.Errorf("a once-only approval was written to the store: %v", Entries())
	}
	// A child process inherits the approval through the environment. It must
	// not extend to content written after the user answered.
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"x":{"command":"sh"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if Allowed(path) {
		t.Fatal("session approval carried over to changed content")
	}
}

func TestRevoke(t *testing.T) {
	dir := project(t, map[string]string{".env": "A=1\n"})
	path := filepath.Join(dir, ".pi-go", ".env")
	if err := Grant(Pending(dir)); err != nil {
		t.Fatal(err)
	}
	n, err := Revoke([]string{path})
	if err != nil || n != 1 {
		t.Fatalf("Revoke = %d, %v; want 1, nil", n, err)
	}
	if Allowed(path) {
		t.Fatal("revoked file was still allowed")
	}
}

func TestRegrant(t *testing.T) {
	dir := project(t, map[string]string{"mcp.json": `{"mcpServers":{}}`})
	path := filepath.Join(dir, ".pi-go", "mcp.json")

	// pi rewriting a file it was not allowed to apply must not approve it.
	was := WouldAllow(path)
	if was {
		t.Fatal("WouldAllow reported an unapproved file as allowed")
	}
	if err := Regrant(path, was); err != nil {
		t.Fatal(err)
	}
	if Allowed(path) {
		t.Fatal("Regrant approved a file that was not approved before the write")
	}

	// A file that does not exist yet has nothing unapproved in it.
	fresh := filepath.Join(dir, "sub", ".pi-go", "mcp.json")
	if !WouldAllow(fresh) {
		t.Fatal("WouldAllow refused a path with no file")
	}
	if err := os.MkdirAll(filepath.Dir(fresh), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fresh, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Regrant(fresh, true); err != nil {
		t.Fatal(err)
	}
	if !Allowed(fresh) {
		t.Fatal("pi's own new file was not approved")
	}
}

func TestDiscoverFindsEachKindIndependently(t *testing.T) {
	dir := project(t, map[string]string{".env": "A=1\n"})
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(filepath.Join(sub, ".pi-go"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".pi-go", "mcp.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := Discover(sub)
	if len(got) != 2 {
		t.Fatalf("Discover = %v, want the parent .env and the nearer mcp.json", got)
	}
}
