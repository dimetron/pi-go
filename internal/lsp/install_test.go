package lsp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dimetron/pi-go/internal/testenv"
)

const (
	fakeInstallerEnv = "PI_FAKE_LSP_INSTALLER"
	realInstallEnv   = "PI_LSP_INSTALL_E2E"
)

// TestInstallerProcess is not a test: it is the installer the tests below run
// by re-executing this binary. The mode says what it does, and the last
// argument is the directory to fill. Each run leaves a line in <mode file>.
func TestInstallerProcess(t *testing.T) {
	mode := os.Getenv(fakeInstallerEnv)
	if mode == "" {
		t.Skip("helper process")
	}
	stage := os.Args[len(os.Args)-1]
	switch mode {
	case "fail":
		fmt.Println("registry says no")
		os.Exit(3)
	case "hang":
		_ = os.WriteFile(filepath.Join(stage, "partial"), nil, 0o600)
		time.Sleep(time.Minute)
	case "ok":
		if err := copySelf(filepath.Join(stage, fakeServerName())); err != nil {
			fmt.Println(err)
			os.Exit(4)
		}
	}
	os.Exit(0)
}

func fakeServerName() string {
	if runtime.GOOS == "windows" {
		return "server.exe"
	}
	return "server"
}

func copySelf(dst string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// notices collects what the installer tells the user.
type notices struct {
	mu   sync.Mutex
	msgs []string
}

func (n *notices) add(format string, args ...any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.msgs = append(n.msgs, fmt.Sprintf(format, args...))
}

func (n *notices) count(part string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, m := range n.msgs {
		if strings.Contains(m, part) {
			c++
		}
	}
	return c
}

// fakeInstallManager returns a manager for .strict files whose server is
// missing, and whose installer behaves as mode says.
func fakeInstallManager(t *testing.T, mode string) (*Manager, *notices, string) {
	t.Helper()
	home := t.TempDir()
	testenv.SetHome(t, home)
	t.Setenv(EnvAutoInstall, "")
	t.Setenv(fakeInstallerEnv, mode)
	t.Setenv(strictServerEnv, "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(&ManagerConfig{AutoInstall: true, Languages: map[string]*LanguageConfig{"strict": {
		Command: "no-such-server-anywhere", FileExtensions: []string{".strict"}, LanguageID: "strict",
	}}})
	t.Cleanup(mgr.Shutdown)
	mgr.recipes["strict"] = &recipe{
		server: "strictls", version: "v1", runtimes: []string{exe},
		command: func(stage string) []string {
			return []string{exe, "-test.run=^TestInstallerProcess$", stage}
		},
		binaries: []string{fakeServerName()},
		args:     []string{"-test.run=^TestStrictServerProcess$"},
	}
	n := &notices{}
	mgr.installer.notify = n.add
	return mgr, n, filepath.Join(home, ".pi-go", "lsp")
}

func stagingDirs(t *testing.T, root string) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(root, stagingPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

func TestAutoInstall_MissingServerIsInstalledOnceAndThenUsed(t *testing.T) {
	mgr, n, root := fakeInstallManager(t, "ok")
	if !mgr.AnyUsable() {
		t.Error("AnyUsable() = false with an installable server")
	}
	file := filepath.Join(t.TempDir(), "a.strict")
	if err := os.WriteFile(file, []byte("BROKEN"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Many calls arrive while the install runs; none may block or start another.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := mgr.ServerFor(file); err != nil && !errors.Is(err, ErrInstalling) {
				t.Errorf("ServerFor during the install: %v", err)
			}
		})
	}
	wg.Wait()
	mgr.installer.wg.Wait()

	res, err := BuildLSPAfterToolCallback(mgr)(nil, &mockTool{name: "edit"}, nil, map[string]any{"path": file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res["lsp_diagnostics"] == nil {
		t.Errorf("no diagnostics from the installed server: %v", res)
	}
	if got := n.count("installing strictls v1"); got != 1 {
		t.Errorf("installed %d times, want 1: %v", got, n.msgs)
	}
	if got := n.count("strictls v1 is installed"); got != 1 {
		t.Errorf("success reported %d times, want 1: %v", got, n.msgs)
	}
	if got := mgr.Languages()["strict"].Command; !strings.HasPrefix(got, root) {
		t.Errorf("server runs from %s, want it below %s", got, root)
	}
	if left := stagingDirs(t, root); len(left) > 0 {
		t.Errorf("staging directories left behind: %v", left)
	}
}

func TestAutoInstall_FailureIsReportedOnceAndNotRetried(t *testing.T) {
	mgr, n, root := fakeInstallManager(t, "fail")
	if _, err := mgr.ServerFor("a.strict"); !errors.Is(err, ErrInstalling) {
		t.Fatalf("first call: %v, want ErrInstalling", err)
	}
	mgr.installer.wg.Wait()
	for range 3 {
		if _, err := mgr.ServerFor("a.strict"); !errors.Is(err, ErrInstallFailed) {
			t.Fatalf("after the failure: %v, want ErrInstallFailed", err)
		}
	}
	if n.count("installing") != 1 || n.count("registry says no") != 1 || len(n.msgs) != 2 {
		t.Errorf("want one start and one failure with the installer's reason, got %q", n.msgs)
	}
	if left := stagingDirs(t, root); len(left) > 0 {
		t.Errorf("staging directories left behind: %v", left)
	}
}

func TestAutoInstall_ShutdownCancels(t *testing.T) {
	mgr, n, root := fakeInstallManager(t, "hang")
	if _, err := mgr.ServerFor("a.strict"); !errors.Is(err, ErrInstalling) {
		t.Fatalf("ServerFor: %v, want ErrInstalling", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if m, _ := filepath.Glob(filepath.Join(root, stagingPrefix+"*", "partial")); len(m) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the installer never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	mgr.Shutdown()
	if d := time.Since(start); d > 2*shutdownGrace {
		t.Errorf("Shutdown took %v", d)
	}
	if left := stagingDirs(t, root); len(left) > 0 {
		t.Errorf("staging directories left behind: %v", left)
	}
	if n.count("could not install") != 0 {
		t.Errorf("a canceled install was reported as a failure: %v", n.msgs)
	}
	if _, err := mgr.ServerFor("a.strict"); err == nil {
		t.Error("a server was available after Shutdown")
	}
}

func TestAutoInstall_NeedsTheRuntime(t *testing.T) {
	mgr, n, _ := fakeInstallManager(t, "ok")
	mgr.recipes["strict"].runtimes = []string{"no-such-runtime-anywhere"}
	_, err := mgr.ServerFor("a.strict")
	if err == nil || errors.Is(err, ErrInstalling) || !strings.Contains(err.Error(), "not found in PATH") {
		t.Errorf("ServerFor without the runtime: %v", err)
	}
	if len(n.msgs) != 0 {
		t.Errorf("unexpected notices: %v", n.msgs)
	}
}

// The hook runs after every edit, so it must not repeat what the installer said.
func TestAutoInstall_HookStaysQuiet(t *testing.T) {
	sink := captureNotices(t)
	mgr, _, _ := fakeInstallManager(t, "fail")
	hook := BuildLSPAfterToolCallback(mgr)
	for range 2 { // once while installing, once after the failure
		if _, err := hook(nil, &mockTool{name: "edit"}, nil, map[string]any{"path": "a.strict"}, nil); err != nil {
			t.Fatal(err)
		}
		mgr.installer.wg.Wait()
	}
	if got := sink(); len(got) != 0 {
		t.Errorf("the hook raised notices: %q", got)
	}
}

func TestAutoInstall_OffUnlessAskedFor(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	for _, tt := range []struct {
		name string
		cfg  *ManagerConfig
		env  string
		want bool
	}{
		{"nil config", nil, "", false},
		{"zero config", &ManagerConfig{}, "", false},
		{"enabled", &ManagerConfig{AutoInstall: true}, "", true},
		{"environment wins", &ManagerConfig{AutoInstall: true}, "off", false},
		{"environment cannot enable", &ManagerConfig{}, "1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvAutoInstall, tt.env)
			mgr := NewManager(tt.cfg)
			t.Cleanup(mgr.Shutdown)
			if got := mgr.installer != nil; got != tt.want {
				t.Errorf("installs enabled = %v, want %v", got, tt.want)
			}
		})
	}
}

// A server pi installed earlier is found by the next process, with the
// arguments that server needs. Python is the case where they differ.
func TestNewManager_FindsEarlierInstall(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GOPATH", "")
	t.Setenv("GOROOT", "")
	r := defaultRecipes()["python"]
	bin := filepath.Join(home, ".pi-go", "lsp", r.dir(), r.binaries[0])
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(nil)
	t.Cleanup(mgr.Shutdown)
	c := mgr.Languages()["python"]
	if !mgr.Available("python") || c.Command != bin || len(c.Args) != 1 || c.Args[0] != "server" {
		t.Errorf("available=%v config=%+v, want %s server", mgr.Available("python"), c, bin)
	}
}

func TestNewManager_UserServerIsNotInstalled(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	mgr := NewManager(&ManagerConfig{AutoInstall: true, Languages: map[string]*LanguageConfig{
		"go": {Command: "my-own-gopls", FileExtensions: []string{".go"}},
	}})
	t.Cleanup(mgr.Shutdown)
	if _, err := mgr.ServerFor("a.go"); err == nil || errors.Is(err, ErrInstalling) {
		t.Errorf("ServerFor with a custom server: %v, want not found", err)
	}
}

// rustup puts a rust-analyzer on PATH that only works once the component is
// installed. Taking it for the real one would leave Rust without a server.
func TestRustAnalyzerPresent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts and symlinks")
	}
	dir := t.TempDir()
	rustup := filepath.Join(dir, "rustup")
	standIn := filepath.Join(dir, "rust-analyzer")
	if err := os.Symlink(rustup, standIn); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	other := testenv.FakeBinary(t, t.TempDir(), "rust-analyzer")
	for _, tt := range []struct {
		name, script, command string
		want                  bool
	}{
		{"stand-in without the component", "exit 1", standIn, false},
		{"stand-in with the component", "exit 0", standIn, true},
		{"separate binary", "exit 1", other, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.WriteFile(rustup, []byte("#!/bin/sh\n"+tt.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if got := rustAnalyzerPresent(context.Background(), tt.command); got != tt.want {
				t.Errorf("rustAnalyzerPresent = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestRealInstalls downloads and runs the pinned servers, except rust-analyzer,
// which would change the user's toolchain. Set PI_LSP_INSTALL_E2E=1 to run it.
func TestRealInstalls(t *testing.T) {
	if os.Getenv(realInstallEnv) != "1" {
		t.Skipf("set %s=1 to download the language servers", realInstallEnv)
	}
	for lang, files := range map[string]map[string]string{
		"go":         {"go.mod": "module x\n\ngo 1.24\n", "a.go": "package x\n\nvar A int = \"text\"\n"},
		"typescript": {"tsconfig.json": "{}", "a.ts": "export const a: number = 'text';\n"},
		"python":     {"pyproject.toml": "", "a.py": "a: int = 'text'\n"},
	} {
		t.Run(lang, func(t *testing.T) {
			r := defaultRecipes()[lang]
			if !r.runtimeAvailable() {
				t.Skipf("no %v", r.runtimes)
			}
			in := newInstaller(t.TempDir())
			start := time.Now()
			bin, err := in.install(r)
			if err != nil {
				t.Fatal(err)
			}
			out, _ := exec.Command(bin, r.check...).CombinedOutput()
			t.Logf("%s in %v: %s", bin, time.Since(start).Round(time.Millisecond), lastLines(string(out), 2))

			mgr := NewManager(&ManagerConfig{Languages: map[string]*LanguageConfig{
				lang: r.configFor(DefaultLanguages()[lang], bin),
			}})
			defer mgr.Shutdown()
			dir, src := t.TempDir(), ""
			for name, text := range files {
				p := filepath.Join(dir, name)
				if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(name, "a.") {
					src = p
				}
			}
			srv, err := mgr.ServerFor(src)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := srv.Diagnostics(context.Background(), src); err != nil {
				t.Fatal(err)
			}
			for range 300 {
				for _, d := range mgr.CachedDiagnostics(fileURI(src)) {
					t.Logf("%s: %s", d.SeverityString(), d.Message)
					if d.Severity == SeverityError {
						return
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			t.Error("the installed server reported no type error within 30 s")
		})
	}
}
