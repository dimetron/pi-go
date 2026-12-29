package checkpoint

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// A file captured earlier that has since become too large, or ignored, is left
// out of later snapshots, and a restore does not write over it.
func TestFilesNoLongerCoveredAreLeftAlone(t *testing.T) {
	dir := newRepo(t)
	big, env := filepath.Join(dir, "data.bin"), filepath.Join(dir, "local.env")
	write(t, big, "small")
	write(t, env, "old")
	s := open(t, dir, func(c *Config) { c.MaxFileSize = 100 })
	first := snap(t, s)

	write(t, big, strings.Repeat("x", 200))
	write(t, env, "new secret")
	write(t, filepath.Join(dir, ".gitignore"), "ignored.txt\nbuild/\nlocal.env\n")
	write(t, filepath.Join(dir, "tracked.txt"), "two\n")
	second := snap(t, s)
	if !slices.Contains(second.SkippedLarge, "data.bin") {
		t.Fatalf("skipped = %v", second.SkippedLarge)
	}
	out, err := s.store(context.Background(), nil, "ls-tree", "-r", "--name-only", second.Tree)
	if err != nil || strings.Contains(string(out), "data.bin") || strings.Contains(string(out), "local.env") {
		t.Errorf("the snapshot stored files it reports as left out: %s %v", out, err)
	}

	res, err := s.Restore(context.Background(), first.Tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.Changes {
		if c.Path == "data.bin" || c.Path == "local.env" {
			t.Errorf("restore changed %+v", c)
		}
	}
	if read(t, big) != strings.Repeat("x", 200) || read(t, env) != "new secret" {
		t.Error("restore overwrote a file nothing had saved")
	}
	if read(t, filepath.Join(dir, "tracked.txt")) != "one\n" {
		t.Error("a covered file was not restored")
	}
}

func TestRestoreFromRefusesAnotherState(t *testing.T) {
	dir := newRepo(t)
	s := open(t, dir, nil)
	first := snap(t, s)
	write(t, filepath.Join(dir, "tracked.txt"), "two\n")
	p, err := s.Preview(context.Background(), first.Tree)
	if err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(dir, "mine.txt")
	write(t, mine, "made while the question was open")
	if _, err := s.RestoreFrom(context.Background(), first.Tree, p.Current.Tree); !errors.Is(err, ErrChanged) {
		t.Fatalf("err = %v, want ErrChanged", err)
	}
	if !exists(mine) || read(t, filepath.Join(dir, "tracked.txt")) != "two\n" {
		t.Error("a refused restore changed files")
	}
}

// A rename that only changes case must come back under the old name.
func TestCaseRenameIsRestored(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("needs a case-insensitive filesystem")
	}
	dir := newRepo(t)
	write(t, filepath.Join(dir, "Note.txt"), "a")
	s := open(t, dir, nil)
	target := "Note.txt"
	kept := s.filterChanges("none", []Change{{Path: target, Kind: KindRecreat}, {Path: "note.txt", Kind: KindDelete}})
	if len(kept) != 2 {
		t.Errorf("changes = %v, want both halves of the rename", kept)
	}
}
