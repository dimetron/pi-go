package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// These tests need no ripgrep binary: they pin the command line itself, which is
// where the option-injection fix lives.
func TestRgArgs_ModelControlledValuesCannotBecomeFlags(t *testing.T) {
	in := GrepInput{Pattern: "--pre=/tmp/evil.sh", Glob: "--follow", CaseInsensitive: true}
	args := rgArgs(in, "--files")

	sep := slices.Index(args, "--")
	if sep < 0 || sep != len(args)-2 || args[len(args)-1] != "--files" {
		t.Fatalf("the path must be the single argument after --: %v", args)
	}
	e := slices.Index(args, "-e")
	if e < 0 || e+1 >= sep || args[e+1] != in.Pattern {
		t.Fatalf("the pattern must be the value of -e: %v", args)
	}
	if !slices.Contains(args, "--glob=--follow") {
		t.Errorf("the glob must be one --glob= argument: %v", args)
	}
	// Outside those three value slots, no argument may come from the model.
	for i, a := range args {
		if i == e+1 || i == len(args)-1 || a == "--glob=--follow" {
			continue
		}
		if a == in.Pattern || a == "--files" || a == "--follow" {
			t.Errorf("model value leaked into flag position %d: %v", i, args)
		}
	}
	for _, want := range []string{"--no-config", "-i", "--no-ignore", "--line-number"} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %s: %v", want, args)
		}
	}
	if slices.Contains(args, "--follow") || slices.Contains(args, "-L") {
		t.Errorf("rg must not follow links inside the tree: %v", args)
	}
}

func TestRgArgs_OptionalFlagsAbsentByDefault(t *testing.T) {
	args := rgArgs(GrepInput{Pattern: "x"}, ".")
	for _, a := range args {
		if a == "-i" || (len(a) > 7 && a[:7] == "--glob=") {
			t.Errorf("unexpected %q in %v", a, args)
		}
	}
	if args[len(args)-1] != "." {
		t.Errorf("path not last: %v", args)
	}
}

func TestRgSafePath(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	extra := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extra, "e.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, root)
	if err := sb.AddExtraDir(extra); err != nil {
		t.Fatal(err)
	}
	info := func(p string) os.FileInfo {
		t.Helper()
		fi, err := sb.Stat(p)
		if err != nil {
			t.Fatalf("Stat(%s): %v", p, err)
		}
		return fi
	}

	if !rgSafePath(sb, "sub", info("sub")) || !rgSafePath(sb, ".", info(".")) || !rgSafePath(sb, "sub/a.txt", info("sub/a.txt")) {
		t.Error("plain in-root paths must be allowed")
	}
	if rgSafePath(sb, filepath.Join(extra, "e.txt"), info(filepath.Join(extra, "e.txt"))) {
		t.Error("a path in an extra dir must not go to rg, which knows nothing of protections")
	}
	// ../ is resolved against the worktree dir by the sandbox but against rg's cwd by rg.
	if rgSafePath(sb, "../sub", info("sub")) {
		t.Error("a ../ path must not go to rg")
	}
	if rgSafePath(sb, filepath.Join(outside, "x"), info("sub")) {
		t.Error("an absolute path outside every root must not go to rg")
	}

	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(root, "dirlink")); err != nil {
			t.Fatal(err)
		}
		if rgSafePath(sb, "dirlink", info("dirlink")) {
			t.Error("a symlink as the final component must not go to rg: rg follows it out of the root")
		}
	}
}

// With no rg on PATH the call must fail as an error (so grepHandler falls back
// to the Go walker) rather than succeed with an empty result. Runs on any host.
func TestGrepWithRG_MissingBinaryIsAnError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	sb := testSandbox(t, t.TempDir())
	if _, err := grepWithRG(sb, GrepInput{Pattern: "x", Glob: "*.go"}, "."); err == nil {
		t.Fatal("a missing rg binary must be reported, not read as no matches")
	}
}

// grepHandler must not reach for rg at all when the path is unsafe, even on a
// host that has it: the Go walker answers, confined by os.Root.
func TestGrepHandler_UnsafePathNeverUsesRG(t *testing.T) {
	prevAvail, prevDis := rgAvailable, grepRGDisabled
	rgAvailable, grepRGDisabled = true, false
	t.Cleanup(func() { rgAvailable, grepRGDisabled = prevAvail, prevDis })
	// If the handler ran rg it would hit a missing binary and fall back anyway,
	// so make rg a loud failure instead: a stub that records being run.
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "rg-ran")
	if err := os.WriteFile(filepath.Join(bin, "rg"), []byte("#!/bin/sh\n: > "+marker+"\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	outside := t.TempDir()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "s.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t, root)

	out, _ := grepHandler(sb, GrepInput{Pattern: "needle", Path: "link"})
	if _, err := os.Stat(marker); err == nil {
		t.Error("rg was executed for a symlink search path")
	}
	if len(out.Matches) != 0 {
		t.Errorf("symlink search escaped the root: %+v", out.Matches)
	}
	// Control: a plain path does reach rg (the stub), proving the stub works.
	_, _ = grepHandler(sb, GrepInput{Pattern: "needle", Path: "."})
	if _, err := os.Stat(marker); err != nil {
		t.Error("control failed: rg stub was not run for a safe path")
	}
}

// A stub rg stands in for the real binary, so the result parsing runs on hosts
// without ripgrep (CI coverage) and the exit-code contract is pinned: 1 means
// "no matches", anything else is a failure the handler must fall back from.
func TestGrepWithRG_ParsesStubOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	stub := func(body string) {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "rg"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
	}
	sb := testSandbox(t, t.TempDir())

	stub("printf 'a.txt:3:hello world\\nb.txt:7:x:y\\nnot-a-match-line\\nc.txt:zz:bad\\n'\n")
	out, err := grepWithRG(sb, GrepInput{Pattern: "h"}, ".")
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalMatches != 2 || len(out.Matches) != 2 || out.Truncated {
		t.Fatalf("out = %+v", out)
	}
	if m := out.Matches[1]; m.File != "b.txt" || m.Line != 7 || m.Content != "x:y" {
		t.Errorf("colons in the content must survive: %+v", m)
	}

	stub("exit 1\n")
	if out, err := grepWithRG(sb, GrepInput{Pattern: "h"}, "."); err != nil || out.TotalMatches != 0 {
		t.Errorf("exit 1 is no matches, got %+v, %v", out, err)
	}
	stub("exit 2\n")
	if _, err := grepWithRG(sb, GrepInput{Pattern: "h"}, "."); err == nil {
		t.Error("exit 2 must be an error so the handler falls back")
	}
}
