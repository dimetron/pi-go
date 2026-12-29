package checkpoint

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func newRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "proj")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q")
	write(t, filepath.Join(dir, ".gitignore"), "ignored.txt\nbuild/\n")
	write(t, filepath.Join(dir, "tracked.txt"), "one\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func open(t *testing.T, project string, mod func(*Config)) *Store {
	t.Helper()
	cfg := Config{SessionDir: filepath.Join(t.TempDir(), "sess"), Project: project, Home: filepath.Join(t.TempDir(), "nohome")}
	if mod != nil {
		mod(&cfg)
	}
	s, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func snap(t *testing.T, s *Store) Snapshot {
	t.Helper()
	sn, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return sn
}

func paths(cs []Change, k Kind) []string {
	var out []string
	for _, c := range cs {
		if c.Kind == k {
			out = append(out, c.Path)
		}
	}
	slices.Sort(out)
	return out
}

func TestRestoreRevertsEditsDeletesAndCreations(t *testing.T) {
	p := newRepo(t)
	write(t, filepath.Join(p, "untracked.txt"), "u1")
	s := open(t, p, nil)
	a := snap(t, s)

	// "bash" changes: edit tracked, delete untracked, create new file in new dir.
	write(t, filepath.Join(p, "tracked.txt"), "two\n")
	if err := os.Remove(filepath.Join(p, "untracked.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(p, "new", "deep", "f.txt"), "n")

	pv, err := s.Preview(context.Background(), a.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(pv.Changes, KindModify); !slices.Equal(got, []string{"tracked.txt"}) {
		t.Errorf("modify = %v", got)
	}
	if got := paths(pv.Changes, KindRecreat); !slices.Equal(got, []string{"untracked.txt"}) {
		t.Errorf("recreate = %v", got)
	}
	if got := paths(pv.Changes, KindDelete); !slices.Equal(got, []string{"new/deep/f.txt"}) {
		t.Errorf("delete = %v", got)
	}
	if read(t, filepath.Join(p, "tracked.txt")) != "two\n" {
		t.Fatal("Preview changed the tree")
	}

	if _, err := s.Restore(context.Background(), a.Tree); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(p, "tracked.txt")) != "one\n" || read(t, filepath.Join(p, "untracked.txt")) != "u1" {
		t.Error("files not restored")
	}
	if exists(filepath.Join(p, "new")) {
		t.Error("created dir not removed")
	}
	// The user's index and branches are untouched.
	if st := git(t, p, "status", "--porcelain"); strings.Contains(st, "tracked.txt") && !strings.Contains(st, "??") {
		t.Errorf("user status: %q", st)
	}
	if !strings.Contains(git(t, p, "log", "--oneline"), "init") {
		t.Error("history changed")
	}
}

func TestUndoOfUndo(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	a := snap(t, s)
	write(t, filepath.Join(p, "tracked.txt"), "two\n")
	write(t, filepath.Join(p, "made.txt"), "m")

	r1, err := s.Restore(context.Background(), a.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(p, "made.txt")) || read(t, filepath.Join(p, "tracked.txt")) != "one\n" {
		t.Fatal("restore failed")
	}
	if _, err := s.Restore(context.Background(), r1.Undo.Tree); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(p, "tracked.txt")) != "two\n" || read(t, filepath.Join(p, "made.txt")) != "m" {
		t.Error("undo of undo did not bring the changes back")
	}
}

func TestIgnoredAndInfoExcludeUntouched(t *testing.T) {
	p := newRepo(t)
	write(t, filepath.Join(p, ".git", "info", "exclude"), "secret.log\n")
	write(t, filepath.Join(p, "ignored.txt"), "i1")
	write(t, filepath.Join(p, "build", "out.bin"), "b1")
	write(t, filepath.Join(p, "secret.log"), "s1")
	s := open(t, p, nil)
	a := snap(t, s)
	write(t, filepath.Join(p, "ignored.txt"), "i2")
	write(t, filepath.Join(p, "build", "out2.bin"), "b2")
	write(t, filepath.Join(p, "secret.log"), "s2")
	write(t, filepath.Join(p, "real.txt"), "r")
	pv, err := s.Preview(context.Background(), a.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(pv.Changes) != 1 || pv.Changes[0].Path != "real.txt" {
		t.Fatalf("changes = %+v", pv.Changes)
	}
	if _, err := s.Restore(context.Background(), a.Tree); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(p, "ignored.txt")) != "i2" || read(t, filepath.Join(p, "secret.log")) != "s2" || !exists(filepath.Join(p, "build", "out2.bin")) {
		t.Error("ignored files were touched")
	}
}

func TestNestedRepoNotCovered(t *testing.T) {
	p := newRepo(t)
	nested := filepath.Join(p, "vendor", "lib")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, nested, "init", "-q")
	write(t, filepath.Join(nested, "x.txt"), "x1")
	s := open(t, p, nil)
	a := snap(t, s)
	if len(a.NotCovered) != 1 || a.NotCovered[0].Path != "vendor/lib" || a.NotCovered[0].Kind != "nested repository" {
		t.Fatalf("NotCovered = %+v", a.NotCovered)
	}
	write(t, filepath.Join(nested, "x.txt"), "x2")
	write(t, filepath.Join(nested, "y.txt"), "y")
	if _, err := s.Restore(context.Background(), a.Tree); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(nested, "x.txt")) != "x2" || !exists(filepath.Join(nested, "y.txt")) {
		t.Error("nested repo was touched")
	}
}

func TestSubmoduleNotCovered(t *testing.T) {
	p := newRepo(t)
	sub := filepath.Join(t.TempDir(), "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, sub, "init", "-q")
	write(t, filepath.Join(sub, "f"), "f")
	git(t, sub, "add", ".")
	git(t, sub, "commit", "-q", "-m", "s")
	git(t, p, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "mod")
	s := open(t, p, nil)
	a := snap(t, s)
	if len(a.NotCovered) != 1 || a.NotCovered[0].Kind != "submodule" || a.NotCovered[0].Path != "mod" {
		t.Fatalf("NotCovered = %+v", a.NotCovered)
	}
}

func TestLinkedWorktreeUsesCommonInfoExclude(t *testing.T) {
	p := newRepo(t)
	write(t, filepath.Join(p, ".git", "info", "exclude"), "excluded.txt\n")
	wt := filepath.Join(filepath.Dir(p), "linked")
	// Git for Windows ships core.autocrlf=true, which would check tracked.txt
	// out as "one\r\n"; a snapshot keeps the bytes as they are, so the test pins
	// the checkout the way newRepo writes its files.
	git(t, p, "-c", "core.autocrlf=false", "worktree", "add", "-q", "-b", "wt", wt)
	if fi, err := os.Stat(filepath.Join(wt, ".git")); err != nil || fi.IsDir() {
		t.Fatal("expected a .git file")
	}
	write(t, filepath.Join(wt, "excluded.txt"), "e1")
	s := open(t, wt, nil)
	a := snap(t, s)
	write(t, filepath.Join(wt, "excluded.txt"), "e2")
	write(t, filepath.Join(wt, "tracked.txt"), "changed")
	write(t, filepath.Join(wt, "n.txt"), "n")
	if _, err := s.Restore(context.Background(), a.Tree); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(wt, "excluded.txt")) != "e2" {
		t.Error("info/exclude not honored")
	}
	if read(t, filepath.Join(wt, "tracked.txt")) != "one\n" || exists(filepath.Join(wt, "n.txt")) {
		t.Error("linked worktree not restored")
	}
}

func TestSpacesAndUnicodePaths(t *testing.T) {
	p := newRepo(t)
	names := []string{"my file.txt", "dir with space/é ü.txt", "日本語/ファイル.txt", "star*[x].txt", " lead.txt"}
	if runtime.GOOS == "windows" {
		names = names[:3]
	}
	for _, n := range names {
		write(t, filepath.Join(p, filepath.FromSlash(n)), "v1")
	}
	s := open(t, p, nil)
	a := snap(t, s)
	for _, n := range names {
		write(t, filepath.Join(p, filepath.FromSlash(n)), "v2")
	}
	write(t, filepath.Join(p, "créé ici.txt"), "new")
	pv, err := s.Preview(context.Background(), a.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(pv.Changes) != len(names)+1 {
		t.Fatalf("changes = %+v", pv.Changes)
	}
	if _, err := s.Restore(context.Background(), a.Tree); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if read(t, filepath.Join(p, filepath.FromSlash(n))) != "v1" {
			t.Errorf("%q not restored", n)
		}
	}
	if exists(filepath.Join(p, "créé ici.txt")) {
		t.Error("created file kept")
	}
}

func TestLargeUntrackedSkipped(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, func(c *Config) { c.MaxFileSize = 1024 })
	write(t, filepath.Join(p, "big.bin"), strings.Repeat("x", 4096))
	write(t, filepath.Join(p, "small.txt"), "s")
	a := snap(t, s)
	if !slices.Equal(a.SkippedLarge, []string{"big.bin"}) {
		t.Fatalf("skipped = %v", a.SkippedLarge)
	}
	write(t, filepath.Join(p, "big.bin"), "tiny now") // shrinks below the cap
	write(t, filepath.Join(p, "small.txt"), "s2")
	if _, err := s.Restore(context.Background(), a.Tree); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(p, "big.bin")) {
		t.Error("a file skipped at the checkpoint was deleted")
	}
	if read(t, filepath.Join(p, "small.txt")) != "s" {
		t.Error("small not restored")
	}
}

func TestInheritedGitEnvAndCRLF(t *testing.T) {
	p := newRepo(t)
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "bogus"))
	t.Setenv("GIT_WORK_TREE", t.TempDir())
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "idx"))
	write(t, filepath.Join(p, ".gitattributes"), "*.txt text eol=crlf\n")
	write(t, filepath.Join(p, "lf.txt"), "a\nb\n")
	s := open(t, p, nil)
	a := snap(t, s)
	write(t, filepath.Join(p, "lf.txt"), "changed")
	if _, err := s.Restore(context.Background(), a.Tree); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(p, "lf.txt")); got != "a\nb\n" {
		t.Errorf("line endings altered: %q", got)
	}
}

func TestDisabledReasons(t *testing.T) {
	p := newRepo(t)
	ctx := context.Background()
	want := func(err error, r Reason) {
		t.Helper()
		d, ok := Disabled(err)
		if !ok || d.Reason != r {
			t.Fatalf("err = %v, want reason %s", err, r)
		}
	}
	sess := t.TempDir()
	_, err := Open(ctx, Config{SessionDir: sess, Project: p, Home: p})
	want(err, ReasonHomeDir)
	root := string(filepath.Separator)
	if runtime.GOOS == "windows" {
		root = filepath.VolumeName(p) + `\`
	}
	_, err = Open(ctx, Config{SessionDir: sess, Project: root})
	want(err, ReasonRoot)
	nonRepo := t.TempDir()
	if exec.Command("git", "-C", nonRepo, "rev-parse").Run() == nil {
		t.Skip("temp dir is inside a repository")
	}
	_, err = Open(ctx, Config{SessionDir: sess, Project: nonRepo, Home: "x"})
	want(err, ReasonNotRepo)
	t.Setenv("PATH", t.TempDir())
	_, err = Open(ctx, Config{SessionDir: sess, Project: p, Home: "x"})
	want(err, ReasonNoGit)
}

func TestThresholds(t *testing.T) {
	p := newRepo(t)
	write(t, filepath.Join(p, "a"), "1")
	write(t, filepath.Join(p, "b"), "2")
	s := open(t, p, func(c *Config) { c.MaxFiles = 2 })
	_, err := s.Snapshot(context.Background())
	if d, ok := Disabled(err); !ok || d.Reason != ReasonTooManyFiles {
		t.Fatalf("err = %v", err)
	}
	s = open(t, p, func(c *Config) { c.MaxTotalBytes = 3 })
	_, err = s.Snapshot(context.Background())
	if d, ok := Disabled(err); !ok || d.Reason != ReasonTooLarge {
		t.Fatalf("err = %v", err)
	}
	s = open(t, p, func(c *Config) { c.MaxStoreBytes = 1 })
	_, err = s.Snapshot(context.Background())
	if d, ok := Disabled(err); !ok || d.Reason != ReasonStoreFull {
		t.Fatalf("err = %v", err)
	}
}

func TestFirstSnapshotTimeBoxDisablesStore(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, func(c *Config) { c.FirstSnapshotTimeout = time.Nanosecond })
	for range maxSlowFirst - 1 {
		if _, err := s.Snapshot(context.Background()); err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("err = %v, want a timeout", err)
		} else if _, off := Disabled(err); off {
			t.Fatalf("one slow snapshot disabled the store: %v", err)
		}
	}
	_, err := s.Snapshot(context.Background())
	if d, ok := Disabled(err); !ok || d.Reason != ReasonSlowSnapshot {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.Snapshot(context.Background()); err == nil {
		t.Error("store should stay disabled")
	}
}

func TestStorePermissionsAndLocation(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	snap(t, s)
	if filepath.Base(s.Dir()) != "checkpoint" {
		t.Errorf("dir = %s", s.Dir())
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.Dir())
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("mode = %v %v", fi, err)
		}
	}
	if err := s.Remove(); err != nil || exists(s.Dir()) {
		t.Errorf("remove: %v", err)
	}
}

func TestUnknownTreeRejected(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	for _, tr := range []string{"", "--help", strings.Repeat("a", 40)} {
		if _, err := s.Restore(context.Background(), tr); err == nil {
			t.Errorf("Restore(%q) succeeded", tr)
		}
	}
}
