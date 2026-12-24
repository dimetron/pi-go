package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/lsp"
)

// lspRefusals runs every file-taking LSP handler on file and returns each
// handler's Error field. The manager has every language disabled, so a call that
// clears the sandbox ends at "no language server configured": that string is how
// these tests tell "reached the server" from "turned away".
func lspRefusals(t *testing.T, sb *Sandbox, file string) map[string]string {
	t.Helper()
	mgr := lsp.NewManager(&lsp.ManagerConfig{Disabled: allLanguages()})
	t.Cleanup(mgr.Shutdown)

	pos := LSPPositionInput{File: file}
	out := map[string]string{}
	d, _ := lspDiagnosticsHandler(nil, mgr, sb, LSPFileInput{File: file})
	out["diagnostics"] = d.Error
	def, _ := lspDefinitionHandler(nil, mgr, sb, pos)
	out["definition"] = def.Error
	ref, _ := lspReferencesHandler(nil, mgr, sb, pos)
	out["references"] = ref.Error
	h, _ := lspHoverHandler(nil, mgr, sb, pos)
	out["hover"] = h.Error
	sy, _ := lspSymbolsHandler(nil, mgr, sb, LSPFileInput{File: file})
	out["symbols"] = sy.Error
	ca, _ := lspCodeActionHandler(nil, mgr, sb, LSPCodeActionInput{File: file})
	out["code-action"] = ca.Error
	return out
}

func requireTurnedAway(t *testing.T, got map[string]string) {
	t.Helper()
	for name, msg := range got {
		if msg == "" || strings.Contains(msg, "no language server") {
			t.Errorf("%s: file outside the sandbox reached the language server (error=%q)", name, msg)
		}
	}
}

func TestLSPHandlers_RefuseFilesOutsideSandbox(t *testing.T) {
	root := t.TempDir()
	sb := testSandbox(t, root)
	outside := filepath.Join(t.TempDir(), "secret.go")
	if err := os.WriteFile(outside, []byte("package secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("absolute path elsewhere", func(t *testing.T) {
		requireTurnedAway(t, lspRefusals(t, sb, outside))
	})
	t.Run("dot-dot escape", func(t *testing.T) {
		rel, err := filepath.Rel(root, outside)
		if err != nil {
			t.Skip(err)
		}
		requireTurnedAway(t, lspRefusals(t, sb, rel))
	})
	t.Run("nil sandbox fails closed", func(t *testing.T) {
		requireTurnedAway(t, lspRefusals(t, nil, outside))
	})
}

func TestLSPHandlers_RefuseSymlinkOutOfRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := t.TempDir()
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.go"), []byte("package s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.go"), filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, root)

	requireTurnedAway(t, lspRefusals(t, sb, "link.go"))
	requireTurnedAway(t, lspRefusals(t, sb, filepath.Join(root, "dirlink", "secret.go")))
}

func TestLSPHandlers_AllowFilesInsideSandbox(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "a.go"), []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, root)

	for _, name := range []string{"pkg/a.go", "./pkg/a.go", filepath.Join(root, "pkg", "a.go")} {
		for tool, msg := range lspRefusals(t, sb, name) {
			if !strings.Contains(msg, "no language server") {
				t.Errorf("%s %q: legitimate path was refused: %q", tool, name, msg)
			}
		}
	}
}

func TestLSPHandlers_AllowSymlinkInsideRootAndReportRealPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "real.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.go", filepath.Join(root, "alias.go")); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, root)

	got, err := lspConfineFile(sb, "alias.go")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "real.go"); got != want {
		t.Errorf("confined path = %q, want %q (the link resolved)", got, want)
	}
}

func TestLSPHandlers_RefuseProtectedExtraDirFile(t *testing.T) {
	root := t.TempDir()
	extra := t.TempDir()
	if err := os.WriteFile(filepath.Join(extra, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extra, "notes.go"), []byte("package n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, root)
	if err := sb.AddExtraDir(extra, WithProtected("config.json")); err != nil {
		t.Fatal(err)
	}

	requireTurnedAway(t, lspRefusals(t, sb, filepath.Join(extra, "config.json")))
	for tool, msg := range lspRefusals(t, sb, filepath.Join(extra, "notes.go")) {
		if !strings.Contains(msg, "no language server") {
			t.Errorf("%s: unprotected extra-dir file was refused: %q", tool, msg)
		}
	}
}
