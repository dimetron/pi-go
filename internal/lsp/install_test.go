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
	"sync/atomic"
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
			if got := mgr.installer.enabled; got != tt.want {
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
	files := map[string]map[string]string{
		"go":         {"go.mod": "module x\n\ngo 1.24\n", "a.go": "package x\n\nvar A int = \"text\"\n"},
		"typescript": {"tsconfig.json": "{}", "a.ts": "export const a: number = 'text';\n"},
		"python":     {"pyproject.toml": "", "a.py": "a: int = 'text'\n"},
	}
	for _, tt := range []struct {
		name, lang string
		only       []string // the commands on PATH; empty leaves PATH alone
	}{
		{"go", "go", nil},
		{"typescript with bun", "typescript", []string{"bun", "node"}},
		{"typescript with bun and no node", "typescript", []string{"bun"}},
		{"typescript with npx", "typescript", []string{"npx", "node"}},
		{"typescript with npm", "typescript", []string{"npm", "node"}},
		{"python with pip", "python", []string{"python3"}},
	} {
		lang, files := tt.lang, files[tt.lang]
		t.Run(tt.name, func(t *testing.T) {
			if len(tt.only) > 0 {
				limitPath(t, tt.only)
			}
			r := defaultRecipes()[lang]
			if !r.runtimeAvailable() {
				t.Skipf("no %v", r.runtimes)
			}
			in := newInstaller(t.TempDir(), true)
			start := time.Now()
			bin, err := in.install(r)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s in %v", bin, time.Since(start).Round(time.Millisecond))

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

// limitPath leaves only the named commands on PATH, next to the system's own.
func limitPath(t *testing.T, commands []string) {
	t.Helper()
	dir := t.TempDir()
	for _, c := range commands {
		p, err := exec.LookPath(c)
		if err != nil {
			t.Skipf("no %s", c)
		}
		if err := os.Symlink(p, filepath.Join(dir, c)); err != nil {
			t.Skip(err)
		}
	}
	t.Setenv("PATH", strings.Join([]string{dir, "/usr/bin", "/bin"}, string(os.PathListSeparator)))
}

// fakePath makes the named commands the only ones on PATH.
func fakePath(t *testing.T, commands ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, c := range commands {
		testenv.FakeBinary(t, dir, c)
	}
	t.Setenv("PATH", dir)
	t.Setenv("GOPATH", "")
	t.Setenv("GOROOT", "")
}

func TestTypescriptRecipe_PrefersBunThenNpxThenNpm(t *testing.T) {
	for _, tt := range []struct {
		onPath       []string
		tool, launch string
	}{
		{[]string{"node", "npm", "npx", "bun"}, "bun", "node"},
		{[]string{"bun"}, "bun", "bun"},
		{[]string{"node", "npm", "npx"}, "npx", "node"},
		{[]string{"node", "npm"}, "npm", "node"},
	} {
		t.Run(strings.Join(tt.onPath, "+"), func(t *testing.T) {
			fakePath(t, tt.onPath...)
			r := defaultRecipes()["typescript"]
			if got := r.command("stage")[0]; got != tt.tool || r.launch[0] != tt.launch || !r.runtimeAvailable() {
				t.Errorf("installs with %s and runs on %v (available %v), want %s and %s",
					got, r.launch, r.runtimeAvailable(), tt.tool, tt.launch)
			}
		})
	}
	t.Run("npm without node", func(t *testing.T) {
		fakePath(t, "npm", "npx")
		if defaultRecipes()["typescript"].runtimeAvailable() {
			t.Error("nothing could run the server")
		}
	})
}

// A server installed by one tool is used when another is preferred later.
func TestTypescriptRecipe_FindsEveryLayout(t *testing.T) {
	script := filepath.Join("node_modules", "typescript-language-server", "lib", "cli.mjs")
	for _, layout := range []string{script, filepath.Join("_npx", "0a1b", script)} {
		home := t.TempDir()
		testenv.SetHome(t, home)
		fakePath(t, "bun")
		bin := filepath.Join(home, ".pi-go", "lsp", defaultRecipes()["typescript"].dir(), layout)
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		mgr := NewManager(nil)
		t.Cleanup(mgr.Shutdown)
		c := mgr.Languages()["typescript"]
		if got := strings.Join(c.Args, " "); !mgr.Available("typescript") || got != "--bun "+bin+" --stdio" {
			t.Errorf("%s: available=%v, runs %s %s", layout, mgr.Available("typescript"), c.Command, got)
		}
	}
}

// uvx downloads ty by itself, so turning installs off has to reach it too.
func TestNewManager_InstallsOffKeepsUvxOffline(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	fakePath(t, "uvx")
	for _, on := range []bool{false, true} {
		mgr := NewManager(&ManagerConfig{AutoInstall: on})
		t.Cleanup(mgr.Shutdown)
		want := "ty server"
		if !on {
			want = "--offline ty server"
		}
		if got := strings.Join(mgr.Languages()["python"].Args, " "); got != want {
			t.Errorf("installs %v: uvx %s, want uvx %s", on, got, want)
		}
	}
}

func TestNewManager_StandaloneTyWins(t *testing.T) {
	testenv.SetHome(t, t.TempDir())
	for _, others := range [][]string{{"python3"}, {"uvx"}} {
		fakePath(t, append(others, "ty")...)
		mgr := NewManager(&ManagerConfig{AutoInstall: true})
		t.Cleanup(mgr.Shutdown)
		c, err := mgr.ensureInstalled("python")
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(filepath.Base(c.Command), filepath.Ext(c.Command))
		if name != "ty" || len(c.Args) != 1 || c.Args[0] != "server" {
			t.Errorf("next to %v: runs %s %v, want ty server", others, c.Command, c.Args)
		}
	}
}

// The check for a stand-in can hang. It must not hold up edits or run twice.
func TestPresentCheck_RunsOnceInTheBackground(t *testing.T) {
	mgr, n, _ := fakeInstallManager(t, "ok")
	var checks atomic.Int32
	release := make(chan struct{})
	mgr.available["strict"] = true
	mgr.recipes["strict"].present = func(context.Context, string) bool {
		checks.Add(1)
		<-release
		return true
	}
	start := time.Now()
	for range 3 {
		if _, err := mgr.ensureInstalled("strict"); !errors.Is(err, ErrInstalling) {
			t.Fatalf("during the check: %v, want ErrInstalling", err)
		}
	}
	if d := time.Since(start); d > 10*presentWait {
		t.Errorf("three calls took %v", d)
	}
	close(release)
	mgr.installer.wg.Wait()
	if _, err := mgr.ensureInstalled("strict"); err != nil {
		t.Errorf("after the check: %v", err)
	}
	if got := checks.Load(); got != 1 || len(n.msgs) != 0 {
		t.Errorf("%d checks and notices %q, want one check and none", got, n.msgs)
	}
}

func TestPresentCheck_AbsentWithInstallsOff(t *testing.T) {
	mgr, n, _ := fakeInstallManager(t, "ok")
	mgr.installer.enabled = false
	mgr.available["strict"] = true
	mgr.recipes["strict"].present = func(context.Context, string) bool { return false }
	for range 2 {
		_, err := mgr.ensureInstalled("strict")
		if err == nil || errors.Is(err, ErrInstalling) || !strings.Contains(err.Error(), "not found") {
			t.Errorf("ensureInstalled: %v, want not found", err)
		}
	}
	if len(n.msgs) != 0 {
		t.Errorf("unexpected notices: %q", n.msgs)
	}
}

// TestRealUvxDownload checks the same for ty under uvx, with an empty uv cache:
// nothing is downloaded with installs off, and in the background with them on.
func TestRealUvxDownload(t *testing.T) {
	if os.Getenv(realInstallEnv) != "1" {
		t.Skipf("set %s=1 to download the language servers", realInstallEnv)
	}
	if !onPath("uvx") || resolveCommand("ty") != "" {
		t.Skip("needs uvx, and no ty of its own")
	}
	testenv.SetHome(t, t.TempDir())
	t.Setenv("UV_CACHE_DIR", t.TempDir())
	t.Setenv(EnvAutoInstall, "")

	off := NewManager(nil)
	t.Cleanup(off.Shutdown)
	if _, err := off.ServerFor("a.py"); err == nil || errors.Is(err, ErrInstalling) {
		t.Fatalf("installs off: %v, want not found", err)
	}
	on := NewManager(&ManagerConfig{AutoInstall: true})
	t.Cleanup(on.Shutdown)
	if _, err := on.ServerFor("a.py"); !errors.Is(err, ErrInstalling) {
		t.Fatalf("installs on: %v, want ErrInstalling", err)
	}
	on.installer.wg.Wait()
	if _, err := on.ServerFor("a.py"); err != nil {
		t.Fatalf("after the download: %v", err)
	}
	off = NewManager(nil)
	t.Cleanup(off.Shutdown)
	if _, err := off.ServerFor("a.py"); err != nil {
		t.Fatalf("installs off, ty in the cache: %v", err)
	}
}
