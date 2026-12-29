package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/palace"
	"github.com/dimetron/pi-go/internal/testenv"
)

func TestMemoryCmd_SubcommandsRegistered(t *testing.T) {
	cmd := newMemoryCmd()

	subcommands := make(map[string]bool)
	for _, sub := range cmd.Commands() {
		subcommands[sub.Name()] = true
	}

	for _, name := range []string{"init", "status", "mine", "search", "kg", "wake-up", "recent", "clear"} {
		if !subcommands[name] {
			t.Errorf("missing subcommand %q", name)
		}
	}
}

func TestMemoryClear_RemovesDatabases(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, ".pi-go", "memory", "claude-mem.db"),
		filepath.Join(dir, ".pi-go", "palace.db"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("database"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := runMemoryClear(dir, true, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatalf("clear error: %v", err)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("database still exists: %s", path)
		}
	}
}

func TestMemoryClear_Canceled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".pi-go", "palace.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("database"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runMemoryClear(dir, false, strings.NewReader("n\n"), &bytes.Buffer{}); err != nil {
		t.Fatalf("clear error: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database was removed after cancellation: %v", err)
	}
}

func TestMemoryInit_CreatesDB(t *testing.T) {
	dir := t.TempDir()
	// Create a subdirectory to be detected as a room candidate.
	if err := os.Mkdir(filepath.Join(dir, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}

	err := runMemoryInit(dir, "testproject")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify database was created.
	dbPath := filepath.Join(dir, ".pi-go", "palace.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		t.Error("palace.db was not created")
	}

	// Verify mempalace.yaml was created.
	yamlPath := filepath.Join(dir, "mempalace.yaml")
	if _, err := os.Stat(yamlPath); os.IsNotExist(err) {
		t.Error("mempalace.yaml was not created")
	}

	// Verify yaml content references the wing and rooms.
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !contains(content, "wing: testproject") {
		t.Error("yaml missing wing name")
	}
	if !contains(content, "name: internal") {
		t.Error("yaml missing internal room")
	}
	if !contains(content, "name: cmd") {
		t.Error("yaml missing cmd room")
	}
}

func TestMemoryInit_ExistingYAML(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "mempalace.yaml")
	if err := os.WriteFile(yamlPath, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := runMemoryInit(dir, "test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify existing yaml was not overwritten.
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "existing" {
		t.Error("existing mempalace.yaml was overwritten")
	}
}

func TestMemoryStatus_NoDB(t *testing.T) {
	// Point to a nonexistent path.
	err := runMemoryStatus(filepath.Join(t.TempDir(), "nonexistent.db"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMemoryStatus_EmptyPalace(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "palace.db")

	// Init to create the DB.
	err := runMemoryInit(dir, "test")
	if err != nil {
		t.Fatalf("init error: %v", err)
	}

	// Now check status using the created DB.
	err = runMemoryStatus(filepath.Join(dir, ".pi-go", "palace.db"))
	if err != nil {
		t.Fatalf("status error: %v", err)
	}
	_ = dbPath // used via init
}

func TestScanRoomCandidates(t *testing.T) {
	dir := t.TempDir()

	// Create various directories.
	for _, name := range []string{"internal", "cmd", ".git", "node_modules", "pkg"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Create a file (should be skipped).
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	rooms := scanRoomCandidates(dir)

	roomSet := make(map[string]bool)
	for _, r := range rooms {
		roomSet[r] = true
	}

	if !roomSet["internal"] || !roomSet["cmd"] || !roomSet["pkg"] {
		t.Errorf("expected internal, cmd, pkg in rooms, got %v", rooms)
	}
	if roomSet[".git"] {
		t.Error(".git should be excluded")
	}
	if roomSet["node_modules"] {
		t.Error("node_modules should be excluded")
	}
}

func TestNewMemoryStatusCmd_RunE(t *testing.T) {
	resetGlobalFlags(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "palace.db")
	cmd := newMemoryStatusCmd()
	cmd.SetArgs([]string{"--db", dbPath})
	_ = captureStdout(t, func() {
		_ = cmd.Execute()
	})
}

// Every subcommand opens the palace with the user's embedder settings, so
// keyword_only keeps all of them away from Ollama.
func TestPalaceOptions_HonorsKeywordOnly(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".pi-go"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".pi-go", "config.json"),
		[]byte(`{"palace":{"keyword_only":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := palace.DefaultConfig()
	for _, opt := range palaceOptions("/db") {
		opt(&cfg)
	}
	if cfg.UseOllama || cfg.DBPath != "/db" {
		t.Errorf("UseOllama = %v, DBPath = %q; want false, /db", cfg.UseOllama, cfg.DBPath)
	}
}

// TestMemoryKeywordOnlyEndToEnd mines a project with no embedder configured and
// then opens the result the way a session does.
func TestMemoryKeywordOnlyEndToEnd(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)
	project := t.TempDir()
	for path, content := range map[string]string{
		filepath.Join(home, ".pi-go", "config.json"): `{"palace":{"enabled":true,"keyword_only":true}}`,
		filepath.Join(project, "README.md"):          "The quokka scheduler retries failed jobs three times before giving up on them.\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cmd := newRootCmd()
	cmd.SetArgs([]string{"memory", "mine", project})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("memory mine: %v", err)
	}

	enabled := true
	dbPath := filepath.Join(project, ".pi-go", "palace.db")
	if err := runMemoryStatus(dbPath); err != nil {
		t.Errorf("memory status: %v", err)
	}
	cfg := config.Config{Palace: &config.PalaceConfig{Enabled: &enabled, KeywordOnly: true, DBPath: dbPath}}
	tools, _, closePalace := setupPalace(cfg, nil)
	t.Cleanup(closePalace)
	if len(tools) == 0 {
		t.Error("a mined palace registered no tools")
	}
}

func TestPalaceDBPath(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)
	if got, want := palaceDBPath(&config.Config{}), filepath.Join(home, ".pi-go", "palace.db"); got != want {
		t.Errorf("default = %q, want %q", got, want)
	}
	cfg := &config.Config{Palace: &config.PalaceConfig{DBPath: "/custom.db"}}
	if got := palaceDBPath(cfg); got != "/custom.db" {
		t.Errorf("configured = %q, want /custom.db", got)
	}
}
