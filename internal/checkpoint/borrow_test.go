package checkpoint

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// looseObjects counts the loose objects the store itself holds.
func looseObjects(t *testing.T, s *Store) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(s.Dir(), "objects", "??", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return len(files)
}

// Committed content is read from the project's objects, from a linked worktree
// too; only what git does not have is written to the store.
func TestSnapshotBorrowsProjectObjects(t *testing.T) {
	main := newRepo(t)
	// Git for Windows checks files out with CRLF, which are then not the committed
	// bytes: the store keeps files as they are, so there would be nothing to borrow.
	git(t, main, "config", "core.autocrlf", "false")
	linked := filepath.Join(filepath.Dir(main), "linked")
	git(t, main, "worktree", "add", "-q", linked)
	for name, p := range map[string]string{"main": main, "worktree": linked} {
		t.Run(name, func(t *testing.T) {
			s := open(t, p, nil)
			first := snap(t, s)
			if n := looseObjects(t, s); n != 0 {
				t.Errorf("a clean project wrote %d objects to the store", n)
			}
			write(t, filepath.Join(p, "tracked.txt"), "changed "+name)
			snap(t, s)
			if n := looseObjects(t, s); n != 2 { // the blob and its tree
				t.Errorf("one changed file wrote %d objects, want 2", n)
			}
			if _, err := s.Restore(context.Background(), first.Tree); err != nil {
				t.Fatal(err)
			}
			if got := read(t, filepath.Join(p, "tracked.txt")); got != "one\n" {
				t.Errorf("restored content = %q", got)
			}
		})
	}
}

func TestStoreKeepsOwnObjectsForAnotherHash(t *testing.T) {
	p := newRepo(t)
	if err := os.RemoveAll(filepath.Join(p, ".git")); err != nil {
		t.Fatal(err)
	}
	git(t, p, "init", "-q", "--object-format=sha256")
	git(t, p, "add", ".")
	git(t, p, "commit", "-q", "-m", "init")
	s := open(t, p, nil)
	tree := snap(t, s).Tree
	write(t, filepath.Join(p, "tracked.txt"), "two")
	if _, err := s.Restore(context.Background(), tree); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(p, "tracked.txt")); got != "one\n" {
		t.Errorf("restored content = %q", got)
	}
}

// When git gc removed a borrowed object, a restore must not start: it would
// delete the new files and then fail to bring the old ones back.
func TestRestoreRefusesWhenABorrowedObjectIsGone(t *testing.T) {
	p := newRepo(t)
	write(t, filepath.Join(p, "tracked.txt"), "staged only")
	git(t, p, "add", ".")
	s := open(t, p, nil)
	tree := snap(t, s).Tree
	write(t, filepath.Join(p, "tracked.txt"), "later")
	write(t, filepath.Join(p, "new.txt"), "new")
	git(t, p, "add", ".")
	git(t, p, "prune", "--expire=now")

	_, err := s.Restore(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "git gc") {
		t.Fatalf("err = %v, want it to name git gc", err)
	}
	if read(t, filepath.Join(p, "tracked.txt")) != "later" || read(t, filepath.Join(p, "new.txt")) != "new" {
		t.Error("a refused restore changed the project")
	}
}

func TestSlowFirstSnapshotIsRetried(t *testing.T) {
	p := newRepo(t)
	s := open(t, p, func(c *Config) { c.FirstSnapshotTimeout = time.Nanosecond })
	if _, err := s.Snapshot(context.Background()); err == nil {
		t.Fatal("the time box was ignored")
	}
	s.cfg.FirstSnapshotTimeout = time.Minute
	snap(t, s)
}
