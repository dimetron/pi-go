package lsp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/testenv"
)

// scriptPath makes shell scripts with the given names the only commands on PATH,
// apart from the few utilities they use.
func scriptPath(t *testing.T, scripts map[string]string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts")
	}
	testenv.SetHome(t, t.TempDir())
	t.Setenv("GOPATH", "")
	t.Setenv("GOROOT", "")
	t.Setenv(EnvAutoInstall, "")
	dir := t.TempDir()
	for _, c := range []string{"chmod", "dirname", "mkdir", "touch"} {
		p, err := exec.LookPath(c)
		if err != nil {
			t.Skip(err)
		}
		if err := os.Symlink(p, filepath.Join(dir, c)); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

// Each recipe is run against a stand-in for its tool that accepts only the
// command line the real one needs, and leaves the files the real one leaves.
func TestRecipes_InstallAndConfigure(t *testing.T) {
	const (
		tsPkgs = "typescript-language-server@" + tsServerVersion + " typescript@" + typescriptVersion
		cli    = "node_modules/typescript-language-server/lib/cli.mjs"
		put    = `put() { mkdir -p "$(dirname "$1")" && printf '#!/bin/sh\nexit 0\n' > "$1" && chmod +x "$1"; }` + "\n"
		expect = `want() { [ "$1" = "$2" ] || { echo "got: $1"; exit 9; }; }` + "\n"
	)
	for _, tt := range []struct {
		name, lang string
		scripts    map[string]string
		command    string // base name of what runs the server
		args       string // its arguments; BIN stands for the installed file
		missing    string // pattern that must not be left in the install directory
	}{
		{
			name: "go", lang: "go", command: "gopls",
			scripts: map[string]string{"go": put + expect +
				`want "$*" "install golang.org/x/tools/gopls@` + goplsVersion + `"; put "$GOBIN/gopls"`},
		},
		{
			name: "bun", lang: "typescript", command: "node", args: "BIN --stdio",
			scripts: map[string]string{"node": "exit 0", "bun": put + expect +
				`want "$*" "add --ignore-scripts --exact ` + tsPkgs + `"; [ -f package.json ] || exit 8; put ` + cli},
		},
		{
			name: "npx", lang: "typescript", command: "node", args: "BIN --stdio", missing: "_cacache",
			scripts: map[string]string{"node": "exit 0", "npx": put + expect +
				`want "$1 $2" "--yes --cache"; [ -f package.json ] || exit 8; put "$3/_npx/0a1b/` + cli + `"; mkdir "$3/_cacache"`},
		},
		{
			name: "npm", lang: "typescript", command: "node", args: "BIN --stdio",
			scripts: map[string]string{"node": "exit 0", "npm": put + expect +
				`want "$1 $2" "install --prefix"; put "$3/` + cli + `"`},
		},
		{
			name: "pip", lang: "python", command: "ty", args: "server",
			scripts: map[string]string{"python3": put + expect +
				`want "$1 $2 $3 $4" "-m pip install --target"; put "$5/bin/ty"`},
		},
		{
			name: "uvx", lang: "python", command: "uvx", args: "ty server",
			// Offline, ty is found only after it was run online once.
			scripts: map[string]string{"uvx": `if [ "$1" = --offline ]; then [ -f "$HOME/cached" ]; else touch "$HOME/cached"; fi`},
		},
		{
			name: "rustup", lang: "rust", command: "rust-analyzer",
			scripts: map[string]string{"rustup": expect + `want "$*" "component add rust-analyzer"
				printf '#!/bin/sh\n' > "$(dirname "$0")/rust-analyzer"; chmod +x "$(dirname "$0")/rust-analyzer"`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scriptPath(t, tt.scripts)
			mgr := NewManager(&ManagerConfig{AutoInstall: true})
			t.Cleanup(mgr.Shutdown)
			n := &notices{}
			mgr.installer.notify = n.add
			if _, err := mgr.ensureInstalled(tt.lang); !errors.Is(err, ErrInstalling) {
				t.Fatalf("first use: %v, want ErrInstalling", err)
			}
			mgr.installer.wg.Wait()
			c, err := mgr.ensureInstalled(tt.lang)
			if err != nil {
				t.Fatalf("after the install: %v; notices %q", err, n.msgs)
			}
			bin := mgr.recipes[tt.lang].installed(mgr.installer.root)
			if got, want := strings.Join(c.Args, " "), strings.ReplaceAll(tt.args, "BIN", bin); filepath.Base(c.Command) != tt.command || got != want {
				t.Errorf("runs %s %s, want %s %s", c.Command, got, tt.command, want)
			}
			if tt.missing != "" {
				if left, _ := filepath.Glob(filepath.Join(mgr.installer.root, "*", tt.missing)); len(left) > 0 {
					t.Errorf("left behind: %v", left)
				}
			}
		})
	}
}

func TestInstall_Failures(t *testing.T) {
	scriptPath(t, map[string]string{
		"nothing": "exit 0",
		"broken":  `printf '#!/bin/sh\necho no libc\nexit 1\n' > server; chmod +x server`,
		"refuse":  "exit 5",
	})
	run := func(name string) func(string) []string { return func(string) []string { return []string{name} } }
	for _, tt := range []struct {
		name string
		r    *recipe
		want string
	}{
		{"no binary", &recipe{server: "s", command: run("nothing"), binaries: []string{"server"}}, "without producing s"},
		{"does not start", &recipe{server: "s", command: run("broken"), binaries: []string{"server"}, check: []string{"-v"}}, "does not start: server: exit status 1: no libc"},
		{"tool fails silently", &recipe{server: "s", command: run("refuse"), provides: "s"}, "refuse: exit status 5"},
		{"still not on PATH", &recipe{server: "s", command: run("nothing"), provides: "no-such-server"}, "no-such-server is still not on PATH"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t.TempDir(), true)
			if _, err := in.install(tt.r); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("install: %v, want %q", err, tt.want)
			}
			if left, _ := os.ReadDir(in.root); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
	t.Run("root is a file", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(root, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := newInstaller(root, true).install(&recipe{server: "s", command: run("nothing"), binaries: []string{"server"}}); err == nil {
			t.Error("installed below a file")
		}
	})
}

// A server that is only a stand-in is replaced by an install.
func TestPresentCheck_AbsentIsInstalled(t *testing.T) {
	mgr, n, _ := fakeInstallManager(t, "ok")
	mgr.available["strict"] = true
	mgr.recipes["strict"].present = func(context.Context, string) bool { return false }
	if _, err := mgr.ensureInstalled("strict"); !errors.Is(err, ErrInstalling) {
		t.Fatalf("first use: %v, want ErrInstalling", err)
	}
	mgr.installer.wg.Wait()
	if _, err := mgr.ensureInstalled("strict"); err != nil || n.count("is installed") != 1 {
		t.Errorf("after the install: %v, notices %q", err, n.msgs)
	}
}

func TestRemoveStaleStaging(t *testing.T) {
	in := newInstaller(t.TempDir(), true)
	old := time.Now().Add(-48 * time.Hour)
	for name, stale := range map[string]bool{stagingPrefix + "old": true, stagingPrefix + "new": false, "gopls-v1": true} {
		p := filepath.Join(in.root, name)
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if stale {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	in.removeStaleStaging()
	var left []string
	entries, _ := os.ReadDir(in.root)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if got := strings.Join(left, " "); got != stagingPrefix+"new gopls-v1" {
		t.Errorf("left %q", got)
	}
}

func TestAnyUsable_NeedsAServerOrItsRuntime(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	for _, tt := range []struct {
		onPath  []string
		install bool
		want    bool
	}{
		{nil, true, false},
		{[]string{"go"}, true, true},
		{[]string{"go"}, false, false},
		{[]string{"gopls"}, false, true},
	} {
		fakePath(t, tt.onPath...)
		mgr := NewManager(&ManagerConfig{AutoInstall: tt.install})
		t.Cleanup(mgr.Shutdown)
		if got := mgr.AnyUsable(); got != tt.want {
			t.Errorf("with %v on PATH and installs %v: AnyUsable() = %v", tt.onPath, tt.install, got)
		}
	}
}
