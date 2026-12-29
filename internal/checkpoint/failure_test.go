package checkpoint

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A session directory that is really a file cannot hold a store: Open must say
// so instead of reporting checkpoints as available.
func TestOpenFailsWhenStoreCannotBeCreated(t *testing.T) {
	p := newRepo(t)
	blocker := filepath.Join(t.TempDir(), "file")
	write(t, blocker, "x")
	for name, sess := range map[string]string{
		"session dir is a file": blocker,
		"store dir is a file":   "",
	} {
		t.Run(name, func(t *testing.T) {
			dir := sess
			if dir == "" {
				dir = t.TempDir()
				write(t, filepath.Join(dir, "checkpoint"), "x")
			}
			_, err := Open(context.Background(), Config{SessionDir: dir, Project: p, Home: filepath.Join(t.TempDir(), "h")})
			if err == nil {
				t.Fatal("Open succeeded without a usable store directory")
			}
			if _, ok := Disabled(err); ok {
				t.Errorf("an I/O failure is not a policy decision: %v", err)
			}
		})
	}
	if _, err := Open(context.Background(), Config{}); err == nil {
		t.Error("Open accepted an empty config")
	}
}

// Losing the repository under a live store must surface as errors from every
// entry point, and a restore must not touch the working tree.
func TestStoreReportsALostRepository(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	ctx := context.Background()
	first := snap(t, s)
	write(t, filepath.Join(p, "later.txt"), "new")
	if err := os.RemoveAll(filepath.Join(p, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Snapshot(ctx); err == nil {
		t.Error("Snapshot without a repository succeeded")
	}
	if _, err := s.Preview(ctx, first.Tree); err == nil {
		t.Error("Preview without a repository succeeded")
	}
	if _, err := s.Restore(ctx, first.Tree); err == nil {
		t.Error("Restore without a repository succeeded")
	}
	if read(t, filepath.Join(p, "later.txt")) != "new" {
		t.Error("a failed restore changed the working tree")
	}
}

func TestSnapshotTimeoutAfterTheFirstDoesNotDisable(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	snap(t, s)
	s.cfg.SnapshotTimeout = time.Nanosecond
	_, err := s.Snapshot(context.Background())
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if _, ok := Disabled(err); ok {
		t.Error("a slow later snapshot must not disable the store")
	}
	s.cfg.SnapshotTimeout = time.Minute
	snap(t, s)
}

func TestCanceledSnapshotLeavesNoLock(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	snap(t, s)
	lock := filepath.Join(s.Dir(), "index.lock")
	write(t, lock, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Snapshot(ctx); err == nil {
		t.Fatal("canceled snapshot succeeded")
	}
	if exists(lock) {
		t.Error("a canceled snapshot left index.lock behind")
	}
}

func TestRemoveFileRefusesPathsOutsideTheProject(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	outside := filepath.Join(filepath.Dir(p), "victim.txt")
	write(t, outside, "keep")
	for _, rel := range []string{"", "../victim.txt", "a/../../victim.txt", outside} {
		if err := s.removeFile(rel); err == nil {
			t.Errorf("removeFile(%q) succeeded", rel)
		}
	}
	if read(t, outside) != "keep" {
		t.Error("a file outside the project was deleted")
	}
	// A missing file is already what the restore wants.
	if err := s.removeFile("never/was.txt"); err != nil {
		t.Errorf("removing a missing file: %v", err)
	}
}

// A corrupt skipped-list must not hide deletions: the restore falls back to
// treating no file as skipped.
func TestCorruptSkippedListIsIgnored(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	tree := snap(t, s).Tree
	write(t, s.skippedPath(tree), "{not json")
	if got := s.loadSkipped(tree); got != nil {
		t.Errorf("loadSkipped = %v, want nil", got)
	}
	in := []Change{{Path: "a", Kind: KindDelete}}
	if got := s.filterChanges(tree, in); len(got) != 1 {
		t.Errorf("filterChanges = %v", got)
	}
}

func TestExcludePatternEscapes(t *testing.T) {
	cases := map[string]string{
		"plain":       "/plain",
		"a b":         `/a\ b`,
		"s*[x]?":      `/s\*\[x\]\?`,
		"back\\slash": `/back\\slash`,
		"nl\nname":    "/nl?name",
	}
	for in, want := range cases {
		if got := excludePattern(in, false); got != want {
			t.Errorf("excludePattern(%q) = %q, want %q", in, got, want)
		}
	}
	if got := excludePattern("d", true); got != "/d/" {
		t.Errorf("dir pattern = %q", got)
	}
}

func TestRelToProject(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, nil)
	if got := s.relToProject(p); got != "" {
		t.Errorf("project itself = %q", got)
	}
	if got := s.relToProject(filepath.Join(p, "a", "b")); got != "a/b" {
		t.Errorf("inside = %q", got)
	}
	if got := s.relToProject(filepath.Dir(p)); got != "" {
		t.Errorf("outside = %q", got)
	}
}
