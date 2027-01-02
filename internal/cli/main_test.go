package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain redirects HOME to a throwaway directory for every test in this
// package.
//
// Code under test resolves paths through os.UserHomeDir and writes there —
// ~/.pi-go/config.json, session history, logs. Tests that exercise those paths
// without isolating HOME first will overwrite the developer's real
// configuration: running "go test ./..." was enough to rewrite the default
// model role and theme of the machine running it. Isolating at package scope
// makes that impossible by construction, rather than relying on every future
// test remembering to call t.Setenv("HOME", ...).
//
// Tests that need their own HOME can still override it; t.Setenv restores this
// value rather than the developer's when they finish.
// testBrowserStubEnv switches this binary into stand-in-browser mode. A test
// that needs $BROWSER to point at something runnable sets it and points BROWSER
// at os.Args[0]: the child exits here, before m.Run, so no tests are re-run and
// no real browser is launched. A literal path like /usr/bin/true does not
// travel -- on Windows it fails exec.LookPath, and Open falls through to
// "cmd /c start", which opens the runner's actual browser.
const testBrowserStubEnv = "PI_TEST_BROWSER_STUB"

// realHome and realUserProfile are the values TestMain replaces. A test that
// runs the go tool needs them: under the temporary HOME it would download the
// whole module cache into it, and that cache is read-only, so the cleanup below
// would fail and leave more than 1 GB behind on every run.
var realHome, realUserProfile = os.Getenv("HOME"), os.Getenv("USERPROFILE")

func TestMain(m *testing.M) {
	if os.Getenv(testBrowserStubEnv) != "" {
		os.Exit(0)
	}

	dir, err := os.MkdirTemp("", "pi-go-test-home-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolating HOME: %v\n", err)
		os.Exit(1)
	}
	os.Setenv("HOME", dir)
	os.Setenv("USERPROFILE", dir) // os.UserHomeDir on Windows

	// Most tests here write a project .pi-go file into a temp dir and expect it
	// to be applied; they are about what the file means, not whether it may be
	// applied. The tests of the trust gate itself clear this override.
	os.Setenv("PI_TRUST_PROJECT", "1")

	// A test that edits a source file must not install a language server.
	os.Setenv("PI_LSP_AUTO_INSTALL", "0")

	// lastSessionFile is a package-level var resolved from $HOME at init time,
	// which happens before TestMain runs — setting HOME above cannot reach it.
	// Repoint it explicitly so print-mode tests that do not already override it
	// cannot write to the developer's real ~/.pi-go.
	lastSessionFile = filepath.Join(dir, ".pi-go", "last-session.json")

	code := m.Run()

	if _, err := os.Stat(filepath.Join(dir, "go", "pkg", "mod")); err == nil {
		fmt.Fprintf(os.Stderr, "a test ran the go tool under the temporary HOME and left a module cache in %s\n", dir)
		code = 1
	}
	os.RemoveAll(dir)
	os.Exit(code)
}
