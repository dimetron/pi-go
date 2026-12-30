package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/dimetron/pi-go/internal/run/runtest"
)

// endTurn stops the running turn and waits until the session has written its last
// event, so the test's directory can be removed.
func endTurn(t *testing.T, m *model) {
	t.Helper()
	if m.agentCancel != nil {
		m.agentCancel()
	}
	sess := m.runSession()
	m.stopRunSession()
	select {
	case <-sess.Done():
	case <-time.After(20 * time.Second):
		t.Error("the run session did not end")
	}
}

// openUndo returns a model with a /undo preview on screen for one edited file.
func openUndo(t *testing.T) (m *model, dir string) {
	t.Helper()
	dir = gitRepo(t)
	putFile(t, filepath.Join(dir, "a.txt"), "v1")
	m = undoModel(t, dir)
	rig := runtest.NewRig(t, runtest.Fault{Steps: runtest.Script(runtest.Reply("ok"), runtest.Reply("ok"))})
	m.cfg.Agent, m.cfg.SessionID, m.cfg.Run = rig.Agent, rig.SessionID, rig.Deps
	t.Cleanup(func() { endTurn(t, m) })
	m.checkpointer().take(context.Background(), "edit")
	putFile(t, filepath.Join(dir, "a.txt"), "v2")
	_, cmd := m.handleUndoCommand(nil)
	feed(t, m, cmd)
	return m, dir
}

// From the preview until the restore is done, nothing may start a turn: the
// agent would write the files being restored.
func TestNoTurnStartsWhileUndoIsOpen(t *testing.T) {
	m, dir := openUndo(t)
	m.handleBackground(backgroundMsg{result: bgResult()})
	if m.running || len(m.heldBackground) != 1 {
		t.Fatalf("a background result started a turn during the question: running=%v held=%d", m.running, len(m.heldBackground))
	}
	_, restore, _ := m.handleUndoKey(tea.Key{Code: tea.KeyEnter})
	if m.undo == nil || !m.undo.busy {
		t.Fatal("the restore is not marked as running")
	}
	m.handleInputSubmit(InputSubmitMsg{Text: "next task"})
	m.handleInputSubmit(InputSubmitMsg{Text: "/undo"})
	if m.running || len(m.pendingPrompts) != 1 {
		t.Fatalf("running=%v queued=%d during the restore", m.running, len(m.pendingPrompts))
	}

	feed(t, m, restore)
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "v1" {
		t.Errorf("a.txt = %q after /undo", b)
	}
	if m.undo != nil || !m.running || len(m.pendingPrompts) != 0 || len(m.heldBackground) != 0 {
		t.Errorf("held work did not start: undo=%v running=%v queued=%d held=%d", m.undo, m.running, len(m.pendingPrompts), len(m.heldBackground))
	}
	if m.lastPrompt != "next task" {
		t.Errorf("started %q, want the user's prompt first", m.lastPrompt)
	}
}

func TestCancelingUndoStartsHeldWork(t *testing.T) {
	m, _ := openUndo(t)
	m.handleBackground(backgroundMsg{result: bgResult()})
	m.handleUndoKey(tea.Key{Code: tea.KeyEsc})
	if m.undo != nil || !m.running {
		t.Errorf("undo=%v running=%v after cancel", m.undo, m.running)
	}
}

// A file made while the question was open was not in the list, so it is not
// deleted: the list is made again.
func TestUndoAsksAgainWhenFilesChanged(t *testing.T) {
	m, dir := openUndo(t)
	mine := filepath.Join(dir, "mine.txt")
	putFile(t, mine, "x")
	_, cmd, _ := m.handleUndoKey(tea.Key{Code: tea.KeyEnter})
	_, again := m.Update(cmd())
	if _, err := os.Stat(mine); err != nil {
		t.Fatal("an unlisted file was deleted")
	}
	feed(t, m, again)
	if m.undo == nil || m.undo.busy || !strings.Contains(lastNotice(m), "mine.txt") {
		t.Errorf("no new question naming the file: %q", lastNotice(m))
	}
}
