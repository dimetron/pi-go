package tools

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"google.golang.org/adk/v2/agent"
)

// maxSpillBytes caps one spilled file. A command that prints a gigabyte keeps
// its first maxSpillBytes on disk and no more; the file ends with a marker so a
// reader can tell it is itself cut.
const maxSpillBytes = 16 << 20

// spillDirName is the directory under a session directory that holds the full
// text of truncated tool results, one file per tool call.
const spillDirName = "tool-output"

// spillBaseDir is the directory that holds one subdirectory per session. It
// mirrors the CLI's resolution (PI_SESSIONS_DIR, else $HOME/.pi-go/sessions);
// tools cannot import the CLI, and the session id from the agent context is all
// a tool has to find its session by.
func spillBaseDir() string {
	if dir := strings.TrimSpace(os.Getenv("PI_SESSIONS_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".pi-go", "sessions")
}

// spillTarget names where the full output of one tool call belongs: the
// session directory and the call id. ok is false when there is nowhere to put
// it (no context, no session id, a session that was never persisted — tests and
// headless runs). The session directory must already exist: a spill never
// creates a session. It is resolved once, up front, so a command that outlives
// its turn still spills to the session that started it.
type spillTarget struct {
	sessionDir string
	callID     string
	ok         bool
}

func resolveSpillTarget(ctx agent.Context) (t spillTarget) {
	if ctx == nil {
		return spillTarget{}
	}
	// A partial context (a test double with a nil embedded interface) panics
	// on the accessors; that means "no session", not a crashed tool call.
	defer func() {
		if recover() != nil {
			t = spillTarget{}
		}
	}()
	sid, callID := ctx.SessionID(), ctx.FunctionCallID()
	if !safeName(sid) || !safeName(callID) {
		return spillTarget{}
	}
	base := spillBaseDir()
	if base == "" {
		return spillTarget{}
	}
	dir := filepath.Join(base, sid)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return spillTarget{}
	}
	return spillTarget{sessionDir: dir, callID: callID, ok: true}
}

// path creates the tool-output directory and returns the file for suffix.
func (t spillTarget) path(suffix string) string {
	if !t.ok {
		return ""
	}
	dir := filepath.Join(t.sessionDir, spillDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	return filepath.Join(dir, t.callID+suffix)
}

func spillPath(ctx agent.Context, suffix string) string {
	return resolveSpillTarget(ctx).path(suffix)
}

// safeName reports whether s can be a single path element: call ids are chosen
// by the model provider, so they are not trusted to be free of separators.
func safeName(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 200 {
		return false
	}
	return !strings.ContainsAny(s, `/\:`+"\x00")
}

// Spill writes the full, secret-redacted text of a truncated tool result to
// <session dir>/tool-output/<call-id> and returns the path, or "" when there is
// nowhere to put it or the write failed. It never returns an error: losing the
// spill must not fail a tool call that otherwise succeeded.
func Spill(ctx agent.Context, full string) string {
	return spillSuffix(ctx, "", full)
}

func spillSuffix(ctx agent.Context, suffix, full string) string {
	return spillTargetText(resolveSpillTarget(ctx), suffix, full)
}

// spillTargetText is spillSuffix for a target resolved earlier, so a result
// finished after its tool call returned (a background subagent) still lands in
// the session that asked for it.
func spillTargetText(t spillTarget, suffix, full string) string {
	path := t.path(suffix)
	if path == "" {
		return ""
	}
	w, err := newSpillWriter(path)
	if err != nil {
		return ""
	}
	_, _ = io.WriteString(w, full)
	if w.Close() != nil {
		return ""
	}
	return path
}

// spillReader copies r through the same redacting, capped writer.
func spillReader(ctx agent.Context, r io.Reader) string {
	path := spillPath(ctx, "")
	if path == "" {
		return ""
	}
	w, err := newSpillWriter(path)
	if err != nil {
		return ""
	}
	_, _ = io.Copy(w, r)
	if w.Close() != nil {
		return ""
	}
	return path
}

// spillWriter writes to a 0600 file, redacting secrets as the result is
// redacted and stopping at maxSpillBytes. It redacts whole lines, holding a
// partial last line back, so a secret split across two writes is still seen
// as one.
type spillWriter struct {
	mu      sync.Mutex
	f       *os.File
	pending []byte
	written int64
	capped  bool
}

// maxSpillLine bounds the held-back partial line, so a stream with no newlines
// cannot grow it without limit.
const maxSpillLine = 64 << 10

func newSpillWriter(path string) (*spillWriter, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &spillWriter{f: f}, nil
}

// Write never fails: a full disk or the cap stops the spill, not the command.
func (w *spillWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.capped || w.f == nil {
		return len(p), nil
	}
	w.pending = append(w.pending, p...)
	for {
		i := indexByte(w.pending, '\n')
		if i < 0 {
			break
		}
		w.emit(w.pending[:i+1])
		w.pending = w.pending[i+1:]
	}
	if len(w.pending) > maxSpillLine {
		w.emit(w.pending)
		w.pending = nil
	}
	return len(p), nil
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// emit redacts and writes one chunk. Callers hold w.mu.
func (w *spillWriter) emit(chunk []byte) {
	if w.capped || len(chunk) == 0 {
		return
	}
	out := redactSecrets(string(chunk))
	if room := int64(maxSpillBytes) - w.written; int64(len(out)) > room {
		out = utf8SafeCut(out, int(room)) + "\n... (spill capped)\n"
		w.capped = true
	}
	n, err := io.WriteString(w.f, out)
	w.written += int64(n)
	if err != nil {
		w.capped = true
	}
}

// Close flushes the held-back line and closes the file. Safe to call twice.
func (w *spillWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	w.emit(w.pending)
	w.pending = nil
	err := w.f.Close()
	w.f = nil
	return err
}
