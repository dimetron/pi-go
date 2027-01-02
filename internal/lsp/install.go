package lsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// EnvAutoInstall turns language server installation off for a process and its
// children when set to 0, false, no or off. It wins over the configuration.
const EnvAutoInstall = "PI_LSP_AUTO_INSTALL"

// Pinned versions. An install must not change because upstream published a
// release: typescript 7, for one, no longer ships the tsserver that
// typescript-language-server drives.
const (
	goplsVersion      = "v0.25.0"
	tsServerVersion   = "5.3.0" // the 6.x line needs Node 22.22 or later
	typescriptVersion = "5.9.3"
	tyVersion         = "1.5.0"
)

const (
	// installTimeout bounds one install, including a cold compile of gopls.
	installTimeout = 10 * time.Minute
	// shutdownGrace is how long Shutdown waits for a canceled install to
	// remove its staging directory.
	shutdownGrace = 3 * time.Second
	// presentWait is how long a caller waits for recipe.present before it
	// carries on without the server. The check goes on in the background.
	presentWait = 500 * time.Millisecond
	// stagingPrefix names directories of installs that are still running.
	stagingPrefix = ".staging-"
)

var (
	// ErrInstalling means the server is being installed in the background and
	// the same call will work once that is done.
	ErrInstalling = errors.New("language server is being installed")
	// ErrInstallFailed means an install was tried in this process and failed.
	// The user has been told, and it is not tried again.
	ErrInstallFailed = errors.New("language server install failed")
)

// recipe says how to install one language server with the language's own
// runtime.
type recipe struct {
	server  string // name shown to the user
	version string // empty when the runtime picks the version

	// runtimes are the commands the install needs, all of them on PATH.
	runtimes []string

	// files are written to the staging directory before the install.
	files map[string]string
	// command is the installer's command line; stage is the directory to fill.
	command func(stage string) []string
	// env holds additions to the installer's environment.
	env func(stage string) []string

	// discard names files in the staging directory that the server does not
	// need, such as a download cache.
	discard []string

	// binaries are patterns for the places, below the install directory, where
	// the server may end up. Empty means the runtime keeps the server itself,
	// and provides is the command that runs it.
	binaries []string
	provides string
	// launch is the interpreter the binary is run with, and its arguments.
	launch []string
	// args replace the configured arguments of an installed server.
	args []string
	// check is run against the new binary, to catch one that cannot start.
	check []string

	// present reports whether a command found on PATH is really there.
	// Nil means it always is. It can be slow, so it runs in the background.
	present func(ctx context.Context, command string) bool
	// offline goes before the configured arguments when installs are off, for a
	// command that would otherwise download the server by itself.
	offline []string
}

// dir is the name of the recipe's install directory. It carries the version,
// so raising a pin installs next to the old version instead of over it.
func (r *recipe) dir() string { return r.server + "-" + r.version }

func (r *recipe) label() string { return strings.TrimSpace(r.server + " " + r.version) }

// runtimeAvailable reports whether every command the install needs is on PATH.
func (r *recipe) runtimeAvailable() bool {
	return !slices.ContainsFunc(r.runtimes, func(c string) bool { return !onPath(c) })
}

// defaultRecipes returns the install recipes for the built-in languages, using
// the tools that are on PATH now. Java has none: jdtls is not published through
// a package manager that comes with the JDK.
func defaultRecipes() map[string]*recipe {
	return map[string]*recipe{
		"go": {
			server:   "gopls",
			version:  goplsVersion,
			runtimes: []string{"go"},
			command: func(string) []string {
				return []string{"go", "install", "golang.org/x/tools/gopls@" + goplsVersion}
			},
			env: func(stage string) []string {
				// GOBIN refuses cross-compiled binaries, and -mod=vendor in
				// GOFLAGS refuses a versioned package.
				return []string{"GOBIN=" + stage, "GOOS=", "GOARCH=", "GOFLAGS="}
			},
			binaries: []string{"gopls", "gopls.exe"},
			check:    []string{"version"},
		},
		"typescript": typescriptRecipe(),
		"python":     pythonRecipe(),
		"rust": {
			server:   "rust-analyzer",
			runtimes: []string{"rustup"},
			command: func(string) []string {
				return []string{"rustup", "component", "add", "rust-analyzer"}
			},
			provides: "rust-analyzer",
			present:  rustAnalyzerPresent,
		},
	}
}

// typescriptRecipe installs with bun, else npx, else npm. All three leave the
// same files, so a server one of them installed is found whichever is on PATH
// later. It runs on Node, which it is written for, or on bun without Node.
func typescriptRecipe() *recipe {
	const (
		server     = "typescript-language-server"
		serverPkg  = server + "@" + tsServerVersion
		typescript = "typescript@" + typescriptVersion
	)
	// The script rather than the launcher in .bin, whose name depends on the
	// tool and the platform.
	script := filepath.Join("node_modules", server, "lib", "cli.mjs")
	r := &recipe{
		server:   server,
		version:  tsServerVersion,
		binaries: []string{script, filepath.Join("_npx", "*", script)},
		launch:   []string{"node"},
		args:     []string{"--stdio"},
		check:    []string{"--version"},
	}
	if !onPath("node") && onPath("bun") {
		r.launch = []string{"bun", "--bun"}
	}
	// Without a package.json of its own, the install would go to the nearest
	// directory above that has one.
	ownPackage := map[string]string{"package.json": "{}\n"}
	switch {
	case onPath("bun"):
		r.runtimes = []string{"bun"}
		r.files = ownPackage
		r.command = func(string) []string {
			return []string{"bun", "add", "--ignore-scripts", "--exact", serverPkg, typescript}
		}
	case onPath("npx"):
		r.runtimes = []string{"node", "npx"}
		r.files = ownPackage
		r.command = func(stage string) []string {
			// npx installs into its cache, so the cache goes in the stage.
			return []string{
				"npx", "--yes", "--cache", stage, "--ignore-scripts",
				"-p", serverPkg, "-p", typescript, server, "--version",
			}
		}
		r.discard = []string{"_cacache", "_logs"}
	default:
		r.runtimes = []string{"node", "npm"}
		r.command = func(stage string) []string {
			return []string{
				"npm", "install", "--prefix", stage,
				"--ignore-scripts", "--no-audit", "--no-fund", serverPkg, typescript,
			}
		}
	}
	return r
}

// pythonRecipe has uvx fetch ty into uv's own cache, or installs it with pip
// when uv is missing.
func pythonRecipe() *recipe {
	if onPath("uvx") {
		return &recipe{
			server:   "ty",
			runtimes: []string{"uvx"},
			command:  func(string) []string { return []string{"uvx", "ty", "--version"} },
			provides: "uvx",
			args:     []string{"server"},
			present:  uvxHasTy,
			offline:  []string{"--offline"},
		}
	}
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	return &recipe{
		server:   "ty",
		version:  tyVersion,
		runtimes: []string{python},
		command: func(stage string) []string {
			return []string{
				python, "-m", "pip", "install", "--target", stage,
				"--only-binary", ":all:", "--disable-pip-version-check",
				"ty==" + tyVersion,
			}
		},
		binaries: []string{
			filepath.Join("bin", "ty"), filepath.Join("bin", "ty.exe"),
			filepath.Join("Scripts", "ty.exe"),
		},
		args:  []string{"server"},
		check: []string{"--version"},
	}
}

func onPath(command string) bool {
	_, err := exec.LookPath(command)
	return err == nil
}

// uvxHasTy reports whether uvx can run ty without downloading it.
func uvxHasTy(ctx context.Context, uvx string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, uvx, "--offline", "ty", "--version").Run() == nil
}

// rustAnalyzerPresent tells a real rust-analyzer from the stand-in rustup
// puts on PATH, which exists whether or not the component is installed and
// exits at once when it is not.
func rustAnalyzerPresent(ctx context.Context, command string) bool {
	rustup, err := exec.LookPath("rustup")
	if err != nil || !sameBinary(command, rustup) {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, rustup, "which", "rust-analyzer").Run() == nil
}

// sameBinary reports whether two paths are links to the same file.
func sameBinary(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// installer runs recipes in the background, each at most once per process.
type installer struct {
	enabled bool   // false means check what is there, but install nothing
	root    string // parent of the install directories
	notify  func(format string, args ...any)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newInstaller(root string, enabled bool) *installer {
	ctx, cancel := context.WithCancel(context.Background())
	return &installer{enabled: enabled, root: root, notify: warnf, ctx: ctx, cancel: cancel}
}

// installRoot is where pi keeps the servers it installed, or "" without a home
// directory.
func installRoot() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".pi-go", "lsp")
}

// autoInstallAllowed applies EnvAutoInstall to the configured choice.
func autoInstallAllowed(configured bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvAutoInstall))) {
	case "0", "false", "no", "off":
		return false
	}
	return configured
}

// installed returns the recipe's server below root, or "".
func (r *recipe) installed(root string) string {
	if root == "" || len(r.launch) > 0 && !onPath(r.launch[0]) {
		return ""
	}
	return r.binaryIn(filepath.Join(root, r.dir()))
}

func (r *recipe) binaryIn(dir string) string {
	for _, b := range r.binaries {
		matches, _ := filepath.Glob(filepath.Join(dir, b))
		for _, p := range matches {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p
			}
		}
	}
	return ""
}

// configFor returns a copy of base that runs the installed server.
func (r *recipe) configFor(base *LanguageConfig, command string) *LanguageConfig {
	c := *base
	argv := append(slices.Clone(r.launch), command)
	c.Command = argv[0]
	if p := resolveCommand(argv[0]); p != "" {
		c.Command = p
	}
	if r.args != nil {
		c.Args = append(argv[1:], r.args...)
	}
	return &c
}

// install runs the recipe and returns the path of the server. The work happens
// in a staging directory that is renamed into place at the end, so a canceled
// or failed install leaves nothing that looks installed, and two pi processes
// installing at once cannot mix their files.
func (in *installer) install(r *recipe) (string, error) {
	ctx, cancel := context.WithTimeout(in.ctx, installTimeout)
	defer cancel()

	if len(r.binaries) == 0 {
		// The runtime owns the result. It runs in the current directory, as
		// the server will, because rustup picks the toolchain by directory.
		if err := runStep(ctx, "", nil, r.command("")); err != nil {
			return "", err
		}
		if p := resolveCommand(r.provides); p != "" {
			return p, nil
		}
		return "", fmt.Errorf("%s is still not on PATH after the install", r.provides)
	}

	if err := os.MkdirAll(in.root, 0o755); err != nil {
		return "", err
	}
	in.removeStaleStaging()
	stage, err := os.MkdirTemp(in.root, stagingPrefix)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(stage) }()

	for name, text := range r.files {
		if err := os.WriteFile(filepath.Join(stage, name), []byte(text), 0o644); err != nil {
			return "", err
		}
	}
	var env []string
	if r.env != nil {
		env = r.env(stage)
	}
	// The staging directory is also the working directory. In the project, its
	// go.mod, .npmrc or a stray pip.py would take part in the install.
	if err := runStep(ctx, stage, env, r.command(stage)); err != nil {
		return "", err
	}
	bin := r.binaryIn(stage)
	if bin == "" {
		return "", fmt.Errorf("the install finished without producing %s", r.server)
	}
	if len(r.check) > 0 {
		if err := runStep(ctx, stage, nil, slices.Concat(r.launch, []string{bin}, r.check)); err != nil {
			return "", fmt.Errorf("the installed server does not start: %w", err)
		}
	}

	for _, name := range r.discard {
		_ = os.RemoveAll(filepath.Join(stage, name))
	}

	final := filepath.Join(in.root, r.dir())
	renameErr := os.Rename(stage, final)
	if p := r.installed(in.root); p != "" {
		// Either this install, or that of another pi process that won the race.
		return p, nil
	}
	if renameErr != nil {
		return "", renameErr
	}
	return "", fmt.Errorf("%s is missing from %s", r.server, final)
}

// removeStaleStaging deletes staging directories of installs that were killed.
// A day is far beyond installTimeout, so none of them can still be in use.
func (in *installer) removeStaleStaging() {
	entries, err := os.ReadDir(in.root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), stagingPrefix) {
			continue
		}
		var info fs.FileInfo
		if info, err = e.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(filepath.Join(in.root, e.Name()))
		}
	}
}

// wait gives canceled installs a moment to clean up.
func (in *installer) wait() {
	done := make(chan struct{})
	go func() {
		in.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownGrace):
	}
}

// runStep runs one command quietly. Its output appears only in the error: the
// TUI owns the terminal.
func runStep(ctx context.Context, dir string, env, argv []string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	// Children of a killed installer can hold the output open.
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if detail := lastLines(out.String(), 3); detail != "" {
		return fmt.Errorf("%s: %w: %s", filepath.Base(argv[0]), err, detail)
	}
	return fmt.Errorf("%s: %w", filepath.Base(argv[0]), err)
}

// lastLines joins the last n non-empty lines of s, where tools put the reason.
func lastLines(s string, n int) string {
	var lines []string
	for l := range strings.Lines(s) {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines[max(0, len(lines)-n):], "; ")
}
