package tui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/dimetron/pi-go/internal/checkpoint"
)

func gitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func putFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func undoModel(t *testing.T, project string) *model {
	t.Helper()
	store, err := checkpoint.Open(context.Background(), checkpoint.Config{SessionDir: t.TempDir(), Project: project, Home: t.TempDir()})
	if err != nil {
		t.Fatalf("checkpoint.Open: %v", err)
	}
	m := newTestModel(t)
	m.cfg.Checkpoints = store
	return m
}

// run executes a command returned by Update and feeds its message back.
func feed(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command to run")
	}
	m.Update(cmd())
}

func lastNotice(m *model) string {
	return m.chatModel.Messages[len(m.chatModel.Messages)-1].content
}

func TestUndo_RestoresAndRedoes(t *testing.T) {
	dir := gitRepo(t)
	keep, gone, made := filepath.Join(dir, "keep.txt"), filepath.Join(dir, "gone.txt"), filepath.Join(dir, "made.txt")
	putFile(t, keep, "v1")
	putFile(t, gone, "bye")
	m := undoModel(t, dir)

	if notes := m.checkpointer().take(context.Background(), "refactor everything"); len(notes) != 0 {
		t.Fatalf("unexpected notices %v", notes)
	}
	// The "turn": edit, delete, create.
	putFile(t, keep, "v2")
	_ = os.Remove(gone)
	putFile(t, made, "new")

	_, cmd := m.handleUndoCommand(nil)
	feed(t, m, cmd) // preview
	if m.undo == nil || m.undo.busy {
		t.Fatal("no confirmation pending after the preview")
	}
	prompt := lastNotice(m)
	for _, want := range []string{"keep.txt", "gone.txt", "made.txt", "DELETE files created since", "including any you made yourself", "refactor everything"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("preview lacks %q:\n%s", want, prompt)
		}
	}
	if b, _ := os.ReadFile(keep); string(b) != "v2" {
		t.Fatal("the preview changed files")
	}

	// A stray key does not restore; Enter does.
	m.Update(key('x'))
	if m.undo == nil {
		t.Fatal("a stray key answered the confirmation")
	}
	_, cmd, _ = m.handleUndoKey(tea.Key{Code: tea.KeyEnter})
	feed(t, m, cmd)

	if b, _ := os.ReadFile(keep); string(b) != "v1" {
		t.Errorf("keep.txt = %q, want v1", b)
	}
	if _, err := os.Stat(gone); err != nil {
		t.Errorf("deleted file not recreated: %v", err)
	}
	if _, err := os.Stat(made); !os.IsNotExist(err) {
		t.Errorf("file created since was not removed: %v", err)
	}
	if !strings.Contains(m.pendingNote, "/undo") {
		t.Errorf("the model was not told: %q", m.pendingNote)
	}

	// The next prompt carries the note once.
	m.pendingNote = ""

	// Undo of undo returns to the edited state.
	_, cmd = m.handleUndoCommand([]string{"redo"})
	feed(t, m, cmd)
	_, cmd, _ = m.handleUndoKey(tea.Key{Code: tea.KeyEnter})
	feed(t, m, cmd)
	if b, _ := os.ReadFile(keep); string(b) != "v2" {
		t.Errorf("redo: keep.txt = %q, want v2", b)
	}
	if _, err := os.Stat(made); err != nil {
		t.Errorf("redo: made.txt not back: %v", err)
	}
}

func TestUndo_EscCancelsAndRefusals(t *testing.T) {
	dir := gitRepo(t)
	putFile(t, filepath.Join(dir, "a.txt"), "1")
	m := undoModel(t, dir)

	// Nothing checkpointed yet.
	m.handleUndoCommand(nil)
	if !strings.Contains(lastNotice(m), "Nothing to undo") {
		t.Errorf("got %q", lastNotice(m))
	}
	m.handleUndoCommand([]string{"redo"})
	if !strings.Contains(lastNotice(m), "Nothing to redo") {
		t.Errorf("got %q", lastNotice(m))
	}

	m.checkpointer().take(context.Background(), "p")
	putFile(t, filepath.Join(dir, "a.txt"), "2")

	// Refused while a run is active.
	m.running = true
	_, cmd := m.handleUndoCommand(nil)
	if m.undo != nil {
		t.Error("/undo started during a run")
	}
	_ = cmd
	m.running = false

	_, cmd = m.handleUndoCommand(nil)
	feed(t, m, cmd)
	m.handleUndoKey(tea.Key{Code: tea.KeyEsc})
	if m.undo != nil {
		t.Error("Esc did not cancel")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "2" {
		t.Errorf("a canceled undo changed the file: %q", b)
	}
}

func TestUndo_WithoutCheckpointsSaysSo(t *testing.T) {
	m := newTestModel(t)
	m.handleUndoCommand(nil)
	if !strings.Contains(lastNotice(m), "Checkpoints are off") {
		t.Errorf("got %q", lastNotice(m))
	}
}

func TestCheckpointer_NoticesOnce(t *testing.T) {
	c := &checkpointer{warned: map[string]bool{}}
	s := checkpoint.Snapshot{SkippedLarge: []string{"big.bin"}, NotCovered: []checkpoint.NotCovered{{Path: "sub", Kind: "nested repository"}}}
	if n := c.noticesFor(s); len(n) != 2 {
		t.Fatalf("first: %v", n)
	}
	if n := c.noticesFor(s); len(n) != 0 {
		t.Errorf("repeat: %v", n)
	}
}

func TestUndo_NoteReachesNextPromptOnce(t *testing.T) {
	m := newTestModel(t)
	m.pendingNote = "[pi: the user ran /undo.]"
	m.submitPrompt("hello", nil)
	if m.pendingNote != "" {
		t.Error("the note was not consumed by the next prompt")
	}
	if got := m.chatModel.Messages[len(m.chatModel.Messages)-2].content; got != "hello" {
		t.Errorf("the transcript shows %q; the note is for the model only", got)
	}
}
