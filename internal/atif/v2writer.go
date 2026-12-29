package atif

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/adk/v2/session"
)

// EventsFileName is the name of the ATIF v2.0 events document in a session
// directory, and TrajectoriesFileName the name Consolidate's output takes
// there. Both follow the file extensions the spec assigns the two document
// types.
const (
	EventsFileName       = "trajectory.atif-e.jsonl"
	TrajectoriesFileName = "trajectory.atif.jsonl"
)

// EventWriter appends a session's ATIF v2.0 events document.
//
// The document is append-only: each session event becomes one or two NDJSON
// lines written to the end of the file, so the cost of recording an event does
// not grow with the length of the session. That is the difference from the
// v1 Writer, which has to rewrite its single JSON document to add a step.
//
// It is safe for concurrent use.
type EventWriter struct {
	mu   sync.Mutex
	path string
	meta SessionMeta

	// loaded is set once the file's existing state has been read.
	loaded bool
	// headerWritten is set once the trajectory's agent and environment have
	// been written, so later metadata changes are written as patches.
	headerWritten bool
	// needMeta is set while a new document still lacks its meta line, and
	// tornTail while an existing one ends in a partial line. Both are settled
	// by the first record written.
	needMeta bool
	tornTail bool
	// seq is the sequence number of the last event written.
	seq int64
	// branch is attached to the next step event.
	branch *EventBranch
	calls  callTracker
}

// NewEventWriter returns a writer for the events document at path. Nothing is
// written until the first event is appended.
func NewEventWriter(path string, meta SessionMeta) *EventWriter {
	return &EventWriter{path: path, meta: meta}
}

// Exists reports whether the events document already has content. A session
// recorded before pi-go wrote v2 has none, and its history is added with
// Backfill.
func (w *EventWriter) Exists() bool {
	info, err := os.Stat(w.path)
	return err == nil && info.Size() > 0
}

// AppendEvent records one session event. The OpenTelemetry span in ctx, if
// any, is recorded on the event's step so the step can be found in the live
// trace.
func (w *EventWriter) AppendEvent(ctx context.Context, ev *session.Event) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.begin(); err != nil {
		return err
	}
	var buf bytes.Buffer
	if !w.encodeEvent(&buf, ev, otelExtension(ctx)) {
		return nil
	}
	return w.write(buf.Bytes())
}

// Backfill records the events of a session that has no events document yet,
// in one write. It does nothing if the document already has content, so a
// resumed session is never recorded twice.
func (w *EventWriter) Backfill(events []*session.Event) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.Exists() || len(events) == 0 {
		return nil
	}
	if err := w.begin(); err != nil {
		return err
	}
	var buf bytes.Buffer
	wrote := false
	for _, ev := range events {
		if w.encodeEvent(&buf, ev, nil) {
			wrote = true
		}
	}
	if !wrote {
		return nil
	}
	return w.write(buf.Bytes())
}

// AppendCompaction records that the context window was rewritten: history up
// to a boundary was replaced by a summary, dropped, or pruned.
func (w *EventWriter) AppendCompaction(at time.Time, info CompactionInfo) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.begin(); err != nil {
		return err
	}
	var buf bytes.Buffer
	w.writeHeader(&buf, at)
	w.encode(&buf, TrajectoryEvent{
		Timestamp: formatTime(at),
		Step:      &StepV2{Source: "system", Compaction: &info},
	})
	return w.write(buf.Bytes())
}

// AppendExtension records pi-go's own data as a standalone extension record.
func (w *EventWriter) AppendExtension(at time.Time, data map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.begin(); err != nil {
		return err
	}
	var buf bytes.Buffer
	w.writeHeader(&buf, at)
	w.encodeRecord(&buf, Record{Type: RecordExtension, Extension: &ExtensionPayload{Namespace: ExtPiGo, Data: data}})
	return w.write(buf.Bytes())
}

// SetBranch marks the next step as not continuing from the previous event:
// the session moved to a different line of history. afterEventID is the last
// event the new line shares with what was written before; empty means it
// shares none.
func (w *EventWriter) SetBranch(afterEventID, reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.branch = &EventBranch{Reason: reason}
	if afterEventID != "" {
		w.branch.AfterEventID = new(afterEventID)
	}
}

// SetModel records the model the session runs under. If the trajectory's
// header is already written the change is appended as a patch.
func (w *EventWriter) SetModel(model string) error {
	return w.update(func(m *SessionMeta) bool {
		changed := m.Model != model
		m.Model = model
		return changed
	})
}

// SetProvider records the backend serving the model.
func (w *EventWriter) SetProvider(provider string) error {
	return w.update(func(m *SessionMeta) bool {
		changed := m.Provider != provider
		m.Provider = provider
		return changed
	})
}

// SetVersion records the pi-go build that produced the session.
func (w *EventWriter) SetVersion(version string) error {
	return w.update(func(m *SessionMeta) bool {
		changed := m.Version != version
		m.Version = version
		return changed
	})
}

func (w *EventWriter) update(apply func(*SessionMeta) bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !apply(&w.meta) {
		return nil
	}
	// Before the header is written there is nothing to patch: the header will
	// carry the new value.
	if err := w.begin(); err != nil {
		return err
	}
	if !w.headerWritten {
		return nil
	}
	var buf bytes.Buffer
	w.encode(&buf, TrajectoryEvent{
		Timestamp:  formatTime(time.Now()),
		Trajectory: &TrajectoryInfo{Agent: w.agent()},
	})
	return w.write(buf.Bytes())
}

// begin loads the file's state on first use.
func (w *EventWriter) begin() error {
	if w.loaded {
		return nil
	}
	lines, torn, err := countLines(w.path)
	if err != nil {
		return fmt.Errorf("atif: reading %s: %w", w.path, err)
	}
	w.loaded = true
	if lines == 0 {
		w.needMeta = true
		return nil
	}
	// An existing document already has its header; resume numbering after it.
	w.headerWritten = true
	w.seq = int64(lines - 1)
	// A crash can leave a partial last line. The next record starts on a
	// fresh line so it is not glued to the fragment, which readers skip.
	w.tornTail = torn
	return nil
}

// encodeEvent queues the ATIF events for one session event and reports
// whether there were any.
func (w *EventWriter) encodeEvent(buf *bytes.Buffer, ev *session.Event, ext map[string]any) bool {
	if ev == nil {
		return false
	}
	if ev.ID == CompactionSummaryEventID {
		// History that was already compacted when the document was started:
		// the summary stands in for it.
		w.writeHeader(buf, ev.Timestamp)
		w.encode(buf, TrajectoryEvent{
			Timestamp: formatTime(ev.Timestamp),
			Step: &StepV2{Source: "system", Compaction: &CompactionInfo{
				Boundary: "replace",
				Summary:  eventText(ev),
			}},
		})
		return true
	}

	id := ev.ID
	if id == "" {
		id = fmt.Sprintf("ev-%d", w.seq+1)
	}
	events := convertEventV2(ev, id, &w.calls)
	if len(events) == 0 {
		return false
	}
	w.writeHeader(buf, ev.Timestamp)
	for _, e := range events {
		if e.Step != nil && w.branch != nil {
			e.Branch, w.branch = w.branch, nil
		}
		if e.Step != nil {
			for ns, data := range ext {
				if e.Step.Extensions == nil {
					e.Step.Extensions = make(map[string]any, len(ext))
				}
				e.Step.Extensions[ns] = data
			}
		}
		w.encode(buf, e)
	}
	return true
}

// writeHeader queues the trajectory's agent and environment once.
func (w *EventWriter) writeHeader(buf *bytes.Buffer, at time.Time) {
	if w.headerWritten {
		return
	}
	w.headerWritten = true
	if at.IsZero() {
		at = time.Now()
	}
	info := &TrajectoryInfo{Agent: w.agent()}
	if w.meta.WorkDir != "" || w.meta.OS != "" || w.meta.Arch != "" {
		info.Environments = []Environment{{OS: w.meta.OS, Arch: w.meta.Arch, Cwd: w.meta.WorkDir}}
	}
	if w.meta.ParentSessionID != "" {
		info.ParentTrajectoryID = w.meta.ParentSessionID
		info.ParentReason = "subagent"
	}
	w.encode(buf, TrajectoryEvent{Timestamp: formatTime(at), Trajectory: info})
}

func (w *EventWriter) agent() *AgentMetadata {
	a := &AgentMetadata{Name: w.meta.AgentName, Version: w.meta.Version}
	if model := knownModel(w.meta.Model); model != "" || w.meta.Provider != "" {
		a.Model = &ModelMetadata{Name: model, Provider: w.meta.Provider}
	}
	return a
}

// encode queues one event, giving it the next sequence number and, when it
// has none of its own, an ID derived from that number.
func (w *EventWriter) encode(buf *bytes.Buffer, e TrajectoryEvent) {
	if w.needMeta {
		w.needMeta = false
		w.encodeRecord(buf, Record{Type: RecordMeta, Meta: &DocumentMeta{
			SchemaVersion: SchemaVersionV2,
			DocumentType:  DocumentEvents,
			CreateTime:    formatTime(time.Now()),
		}})
	}
	if w.tornTail {
		w.tornTail = false
		buf.WriteByte('\n')
	}
	w.seq++
	e.Seq = new(w.seq)
	if e.EventID == "" {
		e.EventID = fmt.Sprintf("ev-%d", w.seq)
	}
	w.encodeRecord(buf, Record{
		Type:         RecordEvent,
		SessionID:    w.meta.SessionID,
		TrajectoryID: w.meta.SessionID,
		Event:        &e,
	})
}

func (w *EventWriter) encodeRecord(buf *bytes.Buffer, r Record) {
	data, err := json.Marshal(r)
	if err != nil {
		// A tool argument or response the JSON encoder cannot represent. Losing
		// one line is better than losing the rest of the document.
		return
	}
	buf.Write(data)
	buf.WriteByte('\n')
}

// write appends the queued lines in a single write, so a line is never
// interleaved with another writer's.
func (w *EventWriter) write(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	f, err := os.OpenFile(w.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("atif: opening %s: %w", w.path, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("atif: appending to %s: %w", w.path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("atif: closing %s: %w", w.path, err)
	}
	return nil
}

// countLines returns the number of lines in the file at path and whether the
// last one is missing its newline. A missing file has no lines.
func countLines(path string) (lines int, torn bool, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer f.Close()

	buf := make([]byte, 64*1024)
	last := byte('\n')
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			lines += bytes.Count(buf[:n], []byte{'\n'})
			last = buf[n-1]
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, false, readErr
		}
	}
	if last != '\n' {
		return lines + 1, true, nil
	}
	return lines, false, nil
}

// otelExtension returns the trace context of the span in ctx as an event
// extension, or nil when ctx carries no recording span.
func otelExtension(ctx context.Context) map[string]any {
	if ctx == nil {
		return nil
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return nil
	}
	return map[string]any{ExtOTel: map[string]any{
		"trace_id": sc.TraceID().String(),
		"span_id":  sc.SpanID().String(),
	}}
}

// eventText joins the visible text of an event.
func eventText(ev *session.Event) string {
	if ev.Content == nil {
		return ""
	}
	var texts []string
	for _, part := range ev.Content.Parts {
		if part != nil && part.Text != "" && !part.Thought {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// knownModel drops the placeholder a session carries before its model is set,
// so the document omits the model rather than naming one called "unknown".
func knownModel(model string) string {
	if model == "unknown" {
		return ""
	}
	return model
}
