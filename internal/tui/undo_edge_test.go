package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/checkpoint"
)

func TestNewCheckpointerNilStoreIsNil(t *testing.T) {
	if newCheckpointer(nil) != nil {
		t.Fatal("a nil store must give a nil checkpointer")
	}
	var c *checkpointer
	if got := c.take(context.Background(), "p"); got != nil {
		t.Errorf("nil checkpointer took a snapshot: %v", got)
	}
}

// When the store disables itself the user is told once and the TUI stops asking.
func TestCheckpointerStopsAfterTheStoreDisables(t *testing.T) {
	dir := gitRepo(t)
	putFile(t, filepath.Join(dir, "a.txt"), "1")
	putFile(t, filepath.Join(dir, "b.txt"), "2")
	store, err := checkpoint.Open(context.Background(), checkpoint.Config{
		SessionDir: t.TempDir(), Project: dir, Home: t.TempDir(), MaxFiles: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := newCheckpointer(store)
	notes := c.take(context.Background(), "p")
	if len(notes) != 1 || !strings.Contains(notes[0], "/undo is unavailable") {
		t.Fatalf("notes = %v", notes)
	}
	if again := c.take(context.Background(), "p"); again != nil {
		t.Errorf("a disabled store was asked again: %v", again)
	}
	if _, _, ok := c.target(false); ok {
		t.Error("a failed snapshot left an undo target")
	}
}

// A snapshot failure that is not a policy decision is reported once and does not
// block later turns.
func TestCheckpointerWarnsOnceOnSnapshotFailure(t *testing.T) {
	dir := gitRepo(t)
	putFile(t, filepath.Join(dir, "a.txt"), "1")
	store, err := checkpoint.Open(context.Background(), checkpoint.Config{SessionDir: t.TempDir(), Project: dir, Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	c := newCheckpointer(store)
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	notes := c.take(context.Background(), "p")
	if len(notes) != 1 || !strings.Contains(notes[0], "cannot be undone") {
		t.Fatalf("notes = %v", notes)
	}
	if again := c.take(context.Background(), "p"); again != nil {
		t.Errorf("the failure was reported twice: %v", again)
	}
	if c.off {
		t.Error("a transient failure turned checkpoints off for good")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	c.warned = map[string]bool{}
	if got := c.take(canceled, "p"); got != nil {
		t.Errorf("a canceled turn produced a warning: %v", got)
	}
}

func TestCheckpointNoticesAreReportedOncePerPathSet(t *testing.T) {
	c := newCheckpointer(&checkpoint.Store{})
	snap := checkpoint.Snapshot{
		NotCovered:   []checkpoint.NotCovered{{Path: "vendor/x", Kind: "nested repository"}},
		SkippedLarge: []string{"big.bin", "huge.bin"},
	}
	first := c.noticesFor(snap)
	if len(first) != 2 || !strings.Contains(first[0], "vendor/x (nested repository)") ||
		!strings.Contains(first[1], "2 large untracked file(s), e.g. big.bin") {
		t.Fatalf("notices = %v", first)
	}
	if again := c.noticesFor(snap); len(again) != 0 {
		t.Errorf("repeated: %v", again)
	}
	snap.SkippedLarge = []string{"other.bin"}
	if got := c.noticesFor(snap); len(got) != 1 {
		t.Errorf("a new path set must be reported: %v", got)
	}
}

func TestUndoStackAndRedoBookkeeping(t *testing.T) {
	c := newCheckpointer(&checkpoint.Store{})
	c.stack = []turnCheckpoint{{snap: checkpoint.Snapshot{Tree: "t1"}, prompt: "first"}, {snap: checkpoint.Snapshot{Tree: "t2"}, prompt: strings.Repeat("word ", 40)}}
	snap, label, ok := c.target(false)
	if !ok || snap.Tree != "t2" || !strings.Contains(label, "…") || strings.Count(label, "word") > 13 {
		t.Fatalf("target = %v %q %v", snap.Tree, label, ok)
	}
	if _, _, ok := c.target(true); ok {
		t.Error("redo target exists before any undo")
	}
	c.restored(false, checkpoint.Result{Undo: checkpoint.Snapshot{Tree: "before"}})
	if len(c.stack) != 1 {
		t.Errorf("stack = %d, want the spent checkpoint popped", len(c.stack))
	}
	rs, label, ok := c.target(true)
	if !ok || rs.Tree != "before" || !strings.Contains(label, "before the last /undo") {
		t.Errorf("redo target = %v %q %v", rs.Tree, label, ok)
	}
	c.restored(true, checkpoint.Result{})
	if _, _, ok := c.target(true); ok {
		t.Error("redo point survived being used")
	}
}

func TestUndoCommandRefusals(t *testing.T) {
	m := newTestModel(t)
	m.running = true
	m.handleUndoCommand(nil)
	if m.flash == "" || !strings.Contains(m.flash, "unavailable while the agent is running") {
		t.Errorf("flash = %q", m.flash)
	}
	m.running = false
	m.undo = &undoState{busy: true}
	m.handleUndoCommand(nil)
	if !strings.Contains(m.flash, "already running") {
		t.Errorf("flash = %q", m.flash)
	}
	m.undo = nil
	m.handleUndoCommand(nil) // no store configured
	if !strings.Contains(lastNotice(m), "Checkpoints are off") {
		t.Errorf("notice = %q", lastNotice(m))
	}
}

func TestUndoPreviewOutcomes(t *testing.T) {
	m := newTestModel(t)
	m.handleUndoPreview(undoPreviewMsg{err: errors.New("store gone")})
	if m.undo != nil || !strings.Contains(lastNotice(m), "/undo: store gone") {
		t.Errorf("error preview: undo=%v notice=%q", m.undo, lastNotice(m))
	}
	m.handleUndoPreview(undoPreviewMsg{state: undoState{label: "the start"}})
	if m.undo != nil || !strings.Contains(lastNotice(m), "already match the start") {
		t.Errorf("empty preview: undo=%v notice=%q", m.undo, lastNotice(m))
	}
	m.handleUndoDone(undoDoneMsg{err: errors.New("disk full")})
	if !strings.Contains(lastNotice(m), "/undo failed: disk full") || m.pendingNote != "" {
		t.Errorf("failed restore: notice=%q note=%q", lastNotice(m), m.pendingNote)
	}
}

func TestFormatUndoPreviewTruncatesLongLists(t *testing.T) {
	var changes []checkpoint.Change
	for i := range 15 {
		changes = append(changes, checkpoint.Change{Path: fmt.Sprintf("f%02d.go", i), Kind: checkpoint.KindModify})
	}
	changes = append(changes, checkpoint.Change{Path: "new.txt", Kind: checkpoint.KindDelete})
	out := formatUndoPreview(undoState{label: "the start", changes: changes})
	for _, want := range []string{"revert changes in (15)", "f00.go", "… and 3 more", "DELETE files created since then", "new.txt"} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "f14.go") {
		t.Error("the list was not truncated")
	}
}
