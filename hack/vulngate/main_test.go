package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// govulncheck emits concatenated JSON objects, not an array, so the fixtures
// below are written the same way.
const (
	// scanStarted is the message govulncheck opens every run with.
	scanStarted     = `{"config":{"scanner_name":"govulncheck","scanner_version":"v1.11.0"}}`
	advisoryWithFix = `{"osv":{"id":"GO-2024-0001","affected":[{"package":{"name":"example.com/mod"},"ranges":[{"events":[{"introduced":"0"},{"fixed":"1.2.3"}]}]}]}}`
	advisoryNoFix   = `{"osv":{"id":"GO-2025-0002","affected":[{"package":{"name":"example.com/other"},"ranges":[{"events":[{"introduced":"0"}]}]}]}}`
	findingWithFix  = `{"finding":{"osv":"GO-2024-0001"}}`
	findingNoFix    = `{"finding":{"osv":"GO-2025-0002"}}`
)

func runGate(t *testing.T, input string) (int, string) {
	t.Helper()
	var out strings.Builder
	code, err := run(strings.NewReader(scanStarted+input), &out)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return code, out.String()
}

// A finding with no fix is the case that made a plain govulncheck run useless
// here: there is nothing to upgrade to, so failing on it would leave the check
// red forever and train everyone to ignore it.
func TestUnfixedFindingDoesNotFail(t *testing.T) {
	code, out := runGate(t, advisoryNoFix+findingNoFix)

	if code != 0 {
		t.Errorf("exit = %d, want 0 for a finding with no fix", code)
	}
	if !strings.Contains(out, "GO-2025-0002") {
		t.Error("the unfixed finding was not reported; it should still be visible")
	}
	if !strings.Contains(out, "no fix available") {
		t.Error("output does not say why the finding was not failed on")
	}
}

// The other half, and the reason the gate exists: a finding someone can act on
// must stop the build.
func TestFixedFindingFails(t *testing.T) {
	code, out := runGate(t, advisoryWithFix+findingWithFix)

	if code != 1 {
		t.Errorf("exit = %d, want 1 for a finding with a fix", code)
	}
	if !strings.Contains(out, "fixed in 1.2.3") {
		t.Errorf("output does not name the version to upgrade to:\n%s", out)
	}
}

// A fixable finding must fail even when unfixable ones are also present —
// otherwise the noise would hide the one actionable result.
func TestFixedFindingFailsAlongsideUnfixed(t *testing.T) {
	code, out := runGate(t, advisoryNoFix+advisoryWithFix+findingNoFix+findingWithFix)

	if code != 1 {
		t.Errorf("exit = %d, want 1 when any finding has a fix", code)
	}
	if !strings.Contains(out, "GO-2025-0002") || !strings.Contains(out, "GO-2024-0001") {
		t.Error("both findings should be reported")
	}
}

// An advisory govulncheck knows about but does not report a finding for does
// not concern this repository, and must not fail the build. govulncheck emits
// the whole advisory database, so this is the common case by volume.
func TestAdvisoryWithoutFindingIsIgnored(t *testing.T) {
	code, out := runGate(t, advisoryWithFix)

	if code != 0 {
		t.Errorf("exit = %d, want 0 when nothing was actually found", code)
	}
	if strings.Contains(out, "GO-2024-0001") {
		t.Error("an advisory with no finding should not be reported")
	}
}

// A finding whose advisory body never arrived is treated as actionable.
// Silence is the wrong default for a security gate: better to stop the build
// and have someone look than to pass because a field was missing.
func TestFindingWithoutAdvisoryFails(t *testing.T) {
	code, out := runGate(t, findingWithFix)

	if code != 1 {
		t.Errorf("exit = %d, want 1 for a finding with no advisory body", code)
	}
	if !strings.Contains(out, "unknown") {
		t.Errorf("output should mark the fix version as unknown:\n%s", out)
	}
}

func TestCleanRunPasses(t *testing.T) {
	code, out := runGate(t, "")

	if code != 0 {
		t.Errorf("exit = %d, want 0 for no findings", code)
	}
	if !strings.Contains(out, "No findings") {
		t.Errorf("unexpected output: %s", out)
	}
}

// This is the failure the gate used to have: a scan that died before printing
// anything left an empty stream, and the gate read "no findings" into it and
// passed. Not having scanned is not the same as having found nothing.
func TestEmptyStreamFails(t *testing.T) {
	for name, input := range map[string]string{
		"nothing at all":         "",
		"findings but no config": advisoryNoFix + findingNoFix,
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			code, err := run(strings.NewReader(input), &out)
			if code == 0 || err == nil {
				t.Fatalf("code = %d, err = %v; a stream that is not a completed scan must fail", code, err)
			}
			if strings.Contains(out.String(), "No findings") {
				t.Errorf("gate reported a clean result for a scan that did not run: %q", out.String())
			}
		})
	}
}

// A scanner that exits non-zero fails the gate even when it printed a
// well-formed, finding-free stream first.
func TestScanFailsWhenScannerFails(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "govulncheck")
	script := "#!/bin/sh\necho '" + scanStarted + "'\nexit 1\n"
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in scanner is a shell script")
	}
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var out, errOut strings.Builder
	code, err := scan([]string{"./..."}, &out, &errOut)
	if code == 0 || err == nil {
		t.Fatalf("code = %d, err = %v; a failed scanner must fail the gate", code, err)
	}
}

func TestScanPassesCleanRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in scanner is a shell script")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho '" + scanStarted + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "govulncheck"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var out, errOut strings.Builder
	if code, err := scan([]string{"./..."}, &out, &errOut); code != 0 || err != nil {
		t.Fatalf("code = %d, err = %v, want a pass", code, err)
	}
}
