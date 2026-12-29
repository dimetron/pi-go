package tui

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/dimetron/pi-go/internal/checkpoint"
)

// checkpointer takes one file checkpoint before each user turn and remembers
// them so /undo can restore the latest. It is shared by the agent goroutine
// (take) and the Update loop (/undo), so every field is behind mu.
type checkpointer struct {
	store *checkpoint.Store

	mu      sync.Mutex
	stack   []turnCheckpoint
	redo    *checkpoint.Snapshot // state before the last restore; /undo redo returns to it
	off     bool                 // the store disabled itself; stop trying
	warned  map[string]bool
	lastErr string // why the last snapshot failed
}

type turnCheckpoint struct {
	snap   checkpoint.Snapshot
	prompt string
}

func newCheckpointer(s *checkpoint.Store) *checkpointer {
	if s == nil {
		return nil
	}
	return &checkpointer{store: s, warned: map[string]bool{}}
}

// take snapshots the project before a turn and returns notices for the user:
// large files left out, nested repositories not covered, or checkpoints going
// off. Each notice is returned once. A failed snapshot never blocks the turn.
func (c *checkpointer) take(ctx context.Context, prompt string) (notices []string) {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	off := c.off
	c.mu.Unlock()
	if off {
		return nil
	}
	snap, err := c.store.Snapshot(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.lastErr = err.Error()
		if d, ok := checkpoint.Disabled(err); ok {
			c.off = true
			return []string{d.Error() + " — /undo is unavailable from now on"}
		}
		if ctx.Err() == nil && !c.warned["snapshot"] {
			c.warned["snapshot"] = true
			return []string{fmt.Sprintf("checkpoint failed (%v); this turn cannot be undone", err)}
		}
		return nil
	}
	c.stack = append(c.stack, turnCheckpoint{snap: snap, prompt: prompt})
	c.redo = nil // a new turn changes the files: the old redo point is stale
	return c.noticesFor(snap)
}

// takeRecorded is take with the result, duration and file count recorded.
func (c *checkpointer) takeRecorded(ctx context.Context, prompt string, record statsFunc) []string {
	if c == nil {
		record.add("checkpoint", map[string]any{"result": "unavailable"})
		return nil
	}
	c.mu.Lock()
	off, before := c.off, len(c.stack)
	c.mu.Unlock()
	if off {
		record.add("checkpoint", map[string]any{"result": "off"})
		return nil
	}
	start := time.Now()
	notices := c.take(ctx, prompt)
	data := map[string]any{"result": "ok", "duration_ms": time.Since(start).Milliseconds()}
	c.mu.Lock()
	if len(c.stack) > before {
		data["files"] = c.stack[len(c.stack)-1].snap.Files
	} else {
		data["result"], data["error"] = "failed", c.lastErr
	}
	c.mu.Unlock()
	record.add("checkpoint", data)
	return notices
}

// noticesFor reports what a snapshot left out, once per path set.
func (c *checkpointer) noticesFor(s checkpoint.Snapshot) (out []string) {
	if len(s.NotCovered) > 0 {
		var names []string
		for _, n := range s.NotCovered {
			names = append(names, n.Path+" ("+n.Kind+")")
		}
		if key := "nc:" + strings.Join(names, ","); !c.warned[key] {
			c.warned[key] = true
			out = append(out, "checkpoints do not cover: "+strings.Join(names, ", "))
		}
	}
	if len(s.SkippedLarge) > 0 {
		if key := "sl:" + strings.Join(s.SkippedLarge, ","); !c.warned[key] {
			c.warned[key] = true
			out = append(out, fmt.Sprintf("checkpoints skip %d large untracked file(s), e.g. %s; /undo will not touch them",
				len(s.SkippedLarge), s.SkippedLarge[0]))
		}
	}
	return out
}

// target is the snapshot /undo (or /undo redo) would restore, with a label.
func (c *checkpointer) target(redo bool) (checkpoint.Snapshot, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if redo {
		if c.redo == nil {
			return checkpoint.Snapshot{}, "", false
		}
		return *c.redo, "the state before the last /undo", true
	}
	if len(c.stack) == 0 {
		return checkpoint.Snapshot{}, "", false
	}
	t := c.stack[len(c.stack)-1]
	return t.snap, "before your request " + quotePrompt(t.prompt), true
}

// restored records a finished restore: the turn checkpoint is spent and the
// pre-restore state becomes the redo point.
func (c *checkpointer) restored(redo bool, res checkpoint.Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if redo {
		c.redo = nil
		return
	}
	if n := len(c.stack); n > 0 {
		c.stack = c.stack[:n-1]
	}
	undo := res.Undo
	c.redo = &undo
}

func quotePrompt(p string) string {
	p = strings.Join(strings.Fields(p), " ")
	if r := []rune(p); len(r) > 60 {
		p = string(r[:60]) + "…"
	}
	return fmt.Sprintf("%q", p)
}

// undoState is a /undo waiting for confirmation.
//
// While m.undo is set no turn starts, from the user, the queue or a background
// result (see startNextPrompt and handleBackground): the agent would write the
// files being compared or restored. finishUndo starts what was held back.
type undoState struct {
	busy      bool // previewing or restoring: nothing to confirm
	redo      bool
	label     string
	snap      checkpoint.Snapshot
	previewed string // tree of the previewed state; the restore refuses any other
	changes   []checkpoint.Change
}

// finishUndo ends /undo and starts what waited for it: queued prompts first,
// then background results.
func (m *model) finishUndo() tea.Cmd {
	m.undo = nil
	_, cmd := m.startNextPrompt()
	cmds := []tea.Cmd{cmd}
	held := m.heldBackground
	m.heldBackground = nil
	for _, r := range held {
		cmds = append(cmds, m.deliverBackground(r))
	}
	return tea.Batch(cmds...)
}

type undoPreviewMsg struct {
	state undoState
	err   error
}

type undoDoneMsg struct {
	state undoState
	res   checkpoint.Result
	err   error
}

// undoTimeout bounds a preview or restore; both walk the project.
const undoTimeout = 2 * time.Minute

// handleUndoCommand starts /undo [redo]: it previews what would change and
// waits for a confirmation. It refuses while a turn runs, because the agent is
// writing the same files.
func (m *model) handleUndoCommand(args []string) (tea.Model, tea.Cmd) {
	switch {
	case m.running:
		return m, m.setFlash("/undo is unavailable while the agent is running")
	case m.undo != nil && m.undo.busy:
		return m, m.setFlash("/undo is already running")
	}
	cp := m.checkpointer()
	if cp == nil {
		m.chatModel.AppendNotice("Checkpoints are off for this session (no git repository, or the project is too large); /undo is unavailable.")
		return m, nil
	}
	redo := len(args) > 0 && (args[0] == "redo" || args[0] == "undo")
	snap, label, ok := cp.target(redo)
	if !ok {
		msg := "Nothing to undo: no turn has been checkpointed yet."
		if redo {
			msg = "Nothing to redo: there is no earlier /undo."
		}
		m.chatModel.AppendNotice(msg)
		return m, nil
	}
	m.undo = &undoState{busy: true}
	st := undoState{redo: redo, label: label, snap: snap}
	store := cp.store
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), undoTimeout)
		defer cancel()
		p, err := store.Preview(ctx, snap.Tree)
		st.changes, st.previewed = p.Changes, p.Current.Tree
		return undoPreviewMsg{state: st, err: err}
	}
}

// handleUndoPreview lists what a restore would do and asks for confirmation.
func (m *model) handleUndoPreview(msg undoPreviewMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.chatModel.AppendError(fmt.Sprintf("/undo: %v", msg.err))
		return m, m.finishUndo()
	}
	if len(msg.state.changes) == 0 {
		m.chatModel.AppendNotice("Nothing to undo: the files already match " + msg.state.label + ".")
		return m, m.finishUndo()
	}
	st := msg.state
	m.undo = &st
	m.chatModel.AppendNotice(formatUndoPreview(st) + "\nPress Enter to restore, Esc to cancel.")
	return m, nil
}

// formatUndoPreview names the files a restore changes. Deletions are files
// created since the checkpoint, which includes files the user made themselves.
func formatUndoPreview(st undoState) string {
	var mod, rec, del []string
	for _, c := range st.changes {
		switch c.Kind {
		case checkpoint.KindDelete:
			del = append(del, c.Path)
		case checkpoint.KindRecreat:
			rec = append(rec, c.Path)
		default:
			mod = append(mod, c.Path)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Restoring the files to %s will:", st.label)
	section := func(title string, files []string) {
		if len(files) == 0 {
			return
		}
		sort.Strings(files)
		fmt.Fprintf(&b, "\n  %s (%d):", title, len(files))
		for i, f := range files {
			if i == 12 {
				fmt.Fprintf(&b, "\n    … and %d more", len(files)-i)
				break
			}
			b.WriteString("\n    " + f)
		}
	}
	section("revert changes in", mod)
	section("bring back deleted files", rec)
	section("DELETE files created since then — including any you made yourself", del)
	b.WriteString("\nIgnored files and nested repositories are not touched. The current state is saved, so /undo redo returns to it.")
	return b.String()
}

// handleUndoKey resolves the confirmation. Other keys are swallowed so a
// stray press cannot restore.
func (m *model) handleUndoKey(key tea.Key) (tea.Model, tea.Cmd, bool) {
	if m.undo == nil || m.undo.busy {
		return nil, nil, false
	}
	switch {
	case key.Code == tea.KeyEnter:
		st := *m.undo
		m.undo = &undoState{busy: true}
		store := m.checkpointer().store
		return m, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), undoTimeout)
			defer cancel()
			res, err := store.RestoreFrom(ctx, st.snap.Tree, st.previewed)
			return undoDoneMsg{state: st, res: res, err: err}
		}, true
	case isCancelKey(key):
		m.chatModel.AppendMeta("Undo canceled.")
		return m, m.finishUndo(), true
	}
	return m, nil, true
}

// handleUndoDone reports the restore and queues a note for the model: its
// history still says the files were changed, so the next turn is told.
func (m *model) handleUndoDone(msg undoDoneMsg) (tea.Model, tea.Cmd) {
	if errors.Is(msg.err, checkpoint.ErrChanged) {
		m.undo = nil
		m.chatModel.AppendNotice("Files changed since that list was made, so nothing was restored. Checking again.")
		var args []string
		if msg.state.redo {
			args = []string{"redo"}
		}
		return m.handleUndoCommand(args)
	}
	if msg.err != nil {
		m.chatModel.AppendError(fmt.Sprintf("/undo failed: %v", msg.err))
		return m, m.finishUndo()
	}
	m.checkpointer().restored(msg.state.redo, msg.res)
	var del, other int
	for _, c := range msg.res.Changes {
		if c.Kind == checkpoint.KindDelete {
			del++
		} else {
			other++
		}
	}
	m.chatModel.AppendNotice(fmt.Sprintf("Restored the files to %s: %d reverted or recreated, %d removed. /undo redo reverses this.",
		msg.state.label, other, del))
	m.pendingNote = fmt.Sprintf("[pi: the user ran /undo. %d file(s) were reverted or recreated and %d removed, so the project files now match %s. "+
		"Edits you made after that point are gone; re-read files before relying on earlier output.]",
		other, del, msg.state.label)
	return m, m.finishUndo()
}

// checkpointer returns the model's checkpointer, built on first use from
// Config.Checkpoints. Update goroutine only.
func (m *model) checkpointer() *checkpointer {
	if m.cp == nil && m.cfg.Checkpoints != nil {
		m.cp = newCheckpointer(m.cfg.Checkpoints)
	}
	return m.cp
}
