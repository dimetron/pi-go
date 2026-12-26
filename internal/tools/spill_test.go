package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/agent"

	"github.com/dimetron/pi-go/internal/testenv"
)

// spillCtx is the part of agent.Context a spill reads; the embedded nil
// interface panics on anything else, which the spill treats as "no session".
type spillCtx struct {
	agent.Context
	sid, call string
}

func (spillCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (spillCtx) Done() <-chan struct{}       { return nil }
func (spillCtx) Err() error                  { return nil }
func (spillCtx) Value(any) any               { return nil }
func (c spillCtx) SessionID() string         { return c.sid }
func (c spillCtx) FunctionCallID() string    { return c.call }

// spillSession makes a persisted-looking session directory and points the
// spill at it.
func spillSession(t *testing.T) (agent.Context, string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("PI_SESSIONS_DIR", base)
	if err := os.MkdirAll(filepath.Join(base, "sess1"), 0o755); err != nil {
		t.Fatal(err)
	}
	return spillCtx{sid: "sess1", call: "call-1"}, filepath.Join(base, "sess1", spillDirName, "call-1")
}

func TestSpill_WritesRedactedPrivateFile(t *testing.T) {
	ctx, want := spillSession(t)
	secret := "ghp_" + strings.Repeat("a", 30)
	path := Spill(ctx, "line one\ntoken="+secret+"\nlast")
	if path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), secret) || !strings.Contains(string(data), "line one") || !strings.HasSuffix(string(data), "last") {
		t.Errorf("spilled text wrong: %q", data)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v, want 0600", st.Mode().Perm())
		}
	}
}

func TestSpill_SkipsWithoutSession(t *testing.T) {
	base := t.TempDir()
	t.Setenv("PI_SESSIONS_DIR", base)
	for name, ctx := range map[string]agent.Context{
		"nil context":      nil,
		"partial context":  spillCtx{},
		"unknown session":  spillCtx{sid: "nope", call: "c"},
		"unsafe call id":   spillCtx{sid: "x", call: "../../etc"},
		"empty call id":    spillCtx{sid: "x"},
		"no accessor impl": struct{ agent.Context }{},
	} {
		if got := Spill(ctx, "x"); got != "" {
			t.Errorf("%s: spilled to %q", name, got)
		}
	}
	if entries, _ := os.ReadDir(base); len(entries) != 0 {
		t.Errorf("a spill created %v", entries)
	}
}

func TestSpillWriter_CapsAndRedactsAcrossWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	w, err := newSpillWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	secret := "ghp_" + strings.Repeat("b", 30)
	// A secret split across two writes must still be redacted.
	_, _ = w.Write([]byte("a " + secret[:10]))
	_, _ = w.Write([]byte(secret[10:] + "\n"))
	chunk := []byte(strings.Repeat("x", 1023) + "\n")
	for i := 0; i < maxSpillBytes/1024+10; i++ {
		_, _ = w.Write(chunk)
	}
	_ = w.Close()
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), secret[:12]) {
		t.Error("split secret survived")
	}
	if len(data) > maxSpillBytes+64 || !strings.HasSuffix(string(data), "(spill capped)\n") {
		t.Errorf("not capped: len=%d", len(data))
	}
}

func TestReadTruncated_SpillsWholeFile(t *testing.T) {
	ctx, _ := spillSession(t)
	dir := t.TempDir()
	sb := testSandbox(t, dir)
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		b.WriteString("line of text\n")
	}
	b.WriteString("final line marker\n")
	path := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := readHandler(sb, ReadInput{FilePath: path})
	if err != nil || !out.Truncated {
		t.Fatalf("want truncated read, got %+v err=%v", out, err)
	}
	if strings.Contains(out.Content, "final line marker") {
		t.Fatal("test file was not cut")
	}
	out.FullOutputPath = spillRead(ctx, sb, path)
	data, err := os.ReadFile(out.FullOutputPath)
	if err != nil || !strings.Contains(string(data), "final line marker") {
		t.Fatalf("spill lacks dropped text: %v", err)
	}
	if spillRead(nil, sb, path) != "" {
		t.Error("spilled with no session")
	}
}

// A tree capped at 500 entries rarely reaches the byte cap, so the spill is
// asserted through treeRender: an uncut listing equals its full text and gets
// no path, which is what the tool wrapper keys on.
func TestTreeRender_UncutListingHasNoSpill(t *testing.T) {
	dir := t.TempDir()
	sb := testSandbox(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, whole, err := treeRender(sb, TreeInput{})
	if err != nil || out.Tree != whole || out.FullOutputPath != "" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
}

func TestGitFileDiffTruncated_SpillsWholeDiff(t *testing.T) {
	ctx, _ := spillSession(t)
	dir := initGitRepo(t)
	sb := testSandbox(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = exec.Command("git", "-C", dir, "add", "a.txt").Run()
	gitCommit(t, dir, "init")
	var b strings.Builder
	for i := 0; i < 20000; i++ {
		b.WriteString("added line number with padding text\n")
	}
	b.WriteString("zz-last-added-line\n")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := gitFileDiffHandler(sb, ctx, GitFileDiffInput{File: "a.txt"})
	if err != nil || !out.Truncated {
		t.Fatalf("want truncated diff: %+v %v", out, err)
	}
	data, err := os.ReadFile(out.FullOutputPath)
	if err != nil || !strings.Contains(string(data), "zz-last-added-line") {
		t.Fatalf("spill lacks dropped text: %v", err)
	}
}

func TestBashOverflow_SpillsWholeStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	ctx, _ := spillSession(t)
	sb := testSandbox(t, t.TempDir())
	sup := NewBashSupervisor()
	t.Cleanup(sup.KillAll)
	out, err := bashHandler(sb, sup, ctx, BashInput{
		Command: `echo FIRST-LINE; i=0; while [ $i -lt 6000 ]; do echo "padding padding padding padding padding padding padding padding padding $i"; i=$((i+1)); done; echo token=ghp_` + strings.Repeat("c", 30),
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.Stdout, "FIRST-LINE") {
		t.Fatal("output was not dropped")
	}
	if out.FullOutputPath == "" {
		t.Fatalf("no full_output_path; note=%q", out.Note)
	}
	data, err := os.ReadFile(out.FullOutputPath)
	if err != nil || !strings.HasPrefix(string(data), "FIRST-LINE") {
		t.Fatalf("spill lacks the dropped start: %v", err)
	}
	if strings.Contains(string(data), strings.Repeat("c", 30)) {
		t.Error("secret in spill")
	}
}

func TestBashSmallOutput_NoSpill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	ctx, _ := spillSession(t)
	sb := testSandbox(t, t.TempDir())
	sup := NewBashSupervisor()
	t.Cleanup(sup.KillAll)
	out, err := bashHandler(sb, sup, ctx, BashInput{Command: "echo hi"})
	if err != nil || out.FullOutputPath != "" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
}

// The compactor writes only the keys it read, so the path must survive for
// every output struct that carries it. Built from the real structs.
func TestCompactor_PreservesFullOutputPath(t *testing.T) {
	cfg := DefaultCompactorConfig()
	const p = "/s/tool-output/call-9"
	big := strings.Repeat("some output line\n", 6000)
	cases := map[string]any{
		"read":          ReadOutput{Content: big, TotalLines: 6000, Truncated: true, FullOutputPath: p},
		"tree":          TreeOutput{Tree: big, Dirs: 1, Files: 2, FullOutputPath: p},
		"git-file-diff": GitFileDiffOutput{File: "a", Diff: big, Truncated: true, FullOutputPath: p},
		"bash":          BashOutput{Stdout: big, FullOutputPath: p},
	}
	for name, v := range cases {
		r := buildProdResult(t, v)
		applyCompaction(r, compactToolResult(name, nil, r, cfg))
		if r["full_output_path"] != p {
			t.Errorf("%s: full_output_path = %v after compaction", name, r["full_output_path"])
		}
	}
}

func TestSpillBaseDirFallsBackToTheHome(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)
	t.Setenv("PI_SESSIONS_DIR", "  ")
	if got, want := spillBaseDir(), filepath.Join(home, ".pi-go", "sessions"); got != want {
		t.Errorf("spillBaseDir = %q, want %q", got, want)
	}
	t.Setenv("PI_SESSIONS_DIR", "/custom")
	if got := spillBaseDir(); got != "/custom" {
		t.Errorf("explicit dir ignored: %q", got)
	}
}

// A spill that cannot be written is lost quietly: the tool call that produced
// the output must not fail because of it.
func TestSpill_UnwritableDestinationsReturnNothing(t *testing.T) {
	ctx, _ := spillSession(t)
	sessDir := filepath.Dir(filepath.Dir(spillPath(ctx, ""))) // …/sess1
	// tool-output exists as a file: the directory cannot be created.
	if err := os.RemoveAll(filepath.Join(sessDir, spillDirName)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, spillDirName), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Spill(ctx, "text"); got != "" {
		t.Errorf("Spill into an uncreatable dir = %q", got)
	}
	if got := spillReader(ctx, strings.NewReader("text")); got != "" {
		t.Errorf("spillReader into an uncreatable dir = %q", got)
	}
	if got := spillTargetText(spillTarget{}, "", "text"); got != "" {
		t.Errorf("a target with nowhere to go spilled to %q", got)
	}
	if _, err := newSpillWriter(filepath.Join(t.TempDir(), "missing", "f")); err == nil {
		t.Error("newSpillWriter created a file in a missing directory")
	}
}

func TestSpillReaderRedactsAndSuffixSeparatesFiles(t *testing.T) {
	ctx, want := spillSession(t)
	secret := "ghp_" + strings.Repeat("c", 30)
	path := spillReader(ctx, strings.NewReader("a\n"+secret+"\nb"))
	if path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), secret) || !strings.HasSuffix(string(data), "b") {
		t.Errorf("spilled = %q", data)
	}
	if other := spillSuffix(ctx, ".stderr", "err"); other != want+".stderr" {
		t.Errorf("suffix path = %q", other)
	}
}

// A stream with no newline cannot grow the held-back line without bound, and a
// closed writer ignores later writes without failing the command.
func TestSpillWriter_LongLinesFlushAndCloseIsFinal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	w, err := newSpillWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("y", maxSpillLine+10)
	if n, err := w.Write([]byte(long)); err != nil || n != len(long) {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if len(w.pending) != 0 {
		t.Errorf("held back %d bytes of an over-long line", len(w.pending))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if n, err := w.Write([]byte("late")); err != nil || n != 4 {
		t.Errorf("write after close = %d, %v", n, err)
	}
	if data, _ := os.ReadFile(path); string(data) != long {
		t.Errorf("file holds %d bytes, want %d", len(data), len(long))
	}
}

func TestSpillRead_NotebookIsSpilledAsRenderedAndBadPathsAreQuiet(t *testing.T) {
	ctx, _ := spillSession(t)
	dir := t.TempDir()
	sb := testSandbox(t, dir)
	nb := filepath.Join(dir, "analysis.ipynb")
	body := `{"cells":[{"cell_type":"code","source":["print('hello notebook')"],"outputs":[]}]}`
	if err := os.WriteFile(nb, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	path := spillRead(ctx, sb, nb)
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "### Cell 1 [code]") || strings.Contains(string(data), `"cell_type"`) {
		t.Fatalf("notebook spill = %q (%v), want the rendering, not the JSON", data, err)
	}
	bad := filepath.Join(dir, "broken.ipynb")
	if err := os.WriteFile(bad, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := spillRead(ctx, sb, bad); got != "" {
		t.Errorf("an unparsable notebook spilled to %q", got)
	}
	if got := spillRead(ctx, sb, filepath.Join(dir, "missing.txt")); got != "" {
		t.Errorf("a missing file spilled to %q", got)
	}
	if got := spillRead(ctx, sb, filepath.Join(t.TempDir(), "outside.txt")); got != "" {
		t.Errorf("a path outside the sandbox spilled to %q", got)
	}
}
