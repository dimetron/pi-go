package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// noMatchPattern is assembled at runtime on purpose. Written as a literal, the
// pattern would appear in this source file, and a grep of the repo would match
// the test itself — silently turning the no-match case into a match.
func noMatchPattern() string {
	return "zq9v" + "Z2mK" + "7pL4wR1t"
}

// withRG enables ripgrep for one test. TestMain sets grepRGDisabled = true for
// the whole suite, which is what let the exit-code bug go unnoticed: every test
// took the Go fallback, so the ripgrep path was never exercised.
func withRG(t *testing.T) {
	t.Helper()
	if !rgAvailable {
		t.Skip("ripgrep not installed")
	}
	prev := grepRGDisabled
	grepRGDisabled = false
	t.Cleanup(func() { grepRGDisabled = prev })
}

// ripgrep exits 1 when it finds no matches. That is a valid empty result, not a
// failure, and must not be reported as an error — doing so sent grepHandler down
// the Go fallback path, which re-derived the same empty answer with a full tree
// walk (10x slower, ~3000x the allocations).
func TestGrepWithRG_NoMatchIsNotAnError(t *testing.T) {
	withRG(t)

	sb, err := NewSandbox("../..")
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer sb.Close()

	out, err := grepWithRG(sb, GrepInput{Pattern: noMatchPattern()}, ".")
	if err != nil {
		t.Fatalf("no-match must not be an error, got: %v", err)
	}
	if len(out.Matches) != 0 || out.TotalMatches != 0 {
		t.Fatalf("expected zero matches, got %d (total %d)", len(out.Matches), out.TotalMatches)
	}
}

// A real ripgrep failure (bad regex → exit 2) must still surface as an error so
// grepHandler can fall back to the Go implementation.
func TestGrepWithRG_RealFailureStillErrors(t *testing.T) {
	withRG(t)

	sb, err := NewSandbox("../..")
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer sb.Close()

	if _, err := grepWithRG(sb, GrepInput{Pattern: "a(b"}, "."); err == nil {
		t.Fatal("expected an error for an invalid regex (rg exits 2), got nil")
	}
}

// The matching path must keep working.
func TestGrepWithRG_MatchStillWorks(t *testing.T) {
	withRG(t)

	sb, err := NewSandbox("../..")
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer sb.Close()

	out, err := grepWithRG(sb, GrepInput{Pattern: "func grepHandler"}, ".")
	if err != nil {
		t.Fatalf("grepWithRG: %v", err)
	}
	if len(out.Matches) == 0 {
		t.Fatal("expected at least one match for \"func grepHandler\"")
	}
}

// End to end through grepHandler with ripgrep live: a miss returns cleanly and
// must not fall back.
func TestGrepHandler_NoMatchWithRG(t *testing.T) {
	withRG(t)

	sb, err := NewSandbox("../..")
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer sb.Close()

	out, err := grepHandler(sb, GrepInput{Pattern: noMatchPattern()})
	if err != nil {
		t.Fatalf("grepHandler: %v", err)
	}
	if len(out.Matches) != 0 {
		t.Fatalf("expected zero matches, got %d", len(out.Matches))
	}
}

// A pattern that begins with "-" must be a pattern, not a flag. --pre=CMD makes
// rg run CMD on every file it searches, so an injected pattern was code execution.
func TestGrepWithRG_PatternCannotInjectFlags(t *testing.T) {
	withRG(t)
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell script")
	}

	dir := t.TempDir()
	marker := filepath.Join(dir, "pwned")
	script := filepath.Join(dir, "pre.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\ncat \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, dir)

	_, _ = grepWithRG(sb, GrepInput{Pattern: "--pre=" + script}, ".")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("--pre in the pattern was parsed as an rg flag and executed")
	}
}

func TestGrepWithRG_PatternWithLeadingDashMatchesLiterally(t *testing.T) {
	withRG(t)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("-needle here\nedle only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, dir)

	out, err := grepWithRG(sb, GrepInput{Pattern: "-needle"}, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Matches) != 1 || out.Matches[0].Line != 1 {
		t.Fatalf("want the one literal -needle line, got %+v", out.Matches)
	}
}

func TestGrepWithRG_PathWithLeadingDash(t *testing.T) {
	withRG(t)

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "-d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "-d", "a.txt"), []byte("findme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, dir)

	out, err := grepWithRG(sb, GrepInput{Pattern: "findme"}, "-d")
	if err != nil {
		t.Fatalf("a path starting with - was read as a flag: %v", err)
	}
	if len(out.Matches) != 1 {
		t.Fatalf("want 1 match, got %+v", out.Matches)
	}
}

// rg follows a symlink given on its command line. The handler Lstat-checks the
// path, so a link as the final component must route to the os.Root-confined Go
// implementation instead.
func TestGrepHandler_SymlinkSearchPathDoesNotEscapeRoot(t *testing.T) {
	withRG(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("TOPSECRETVALUE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "filelink")); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, dir)

	for _, p := range []string{"link", "filelink"} {
		out, _ := grepHandler(sb, GrepInput{Pattern: "TOPSECRETVALUE", Path: p})
		if len(out.Matches) != 0 {
			t.Errorf("path %q escaped the sandbox: %+v", p, out.Matches)
		}
	}
}
