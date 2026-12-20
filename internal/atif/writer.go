package atif

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/adk/v2/session"
)

// SessionMeta holds metadata needed to initialize the ATIF trajectory header.
type SessionMeta struct {
	SessionID string
	AgentName string
	// Version is the pi-go build that produced the session.
	Version string
	Model   string
	// Provider is the backend serving Model.
	Provider string
	WorkDir  string
	// OS and Arch describe the host the session ran on.
	OS   string
	Arch string
	// ParentSessionID is set for a session spawned by another session.
	ParentSessionID string
}

// flushInterval bounds how stale the v1 file may be in the middle of a turn.
// Writing it means re-encoding every step so far, so doing that for each
// event makes a session's total write cost grow with the square of its
// length. Tool calls and results inside a turn are batched instead; messages
// and Close always flush.
const flushInterval = 30 * time.Second

// Writer manages incremental writing of an ATIF trajectory file.
// It is safe for concurrent use; each AppendEvent call converts the event,
// appends to the in-memory trajectory, and atomically rewrites the JSON file.
type Writer struct {
	filePath    string
	trajectory  Trajectory
	stepCounter int
	// flushCount is incremented on every successful flush(). Test-only:
	// TestWriterAppendEvents_FlushedExactlyOnce reads it instead of
	// racing a poller against os.Rename to observe temp-file appearance.
	flushCount int
	lastFlush  time.Time
	// now is the clock, replaceable in tests.
	now func() time.Time
	mu  sync.Mutex
}

// FlushCount returns the number of times flush() has completed successfully
// since the Writer was created. It is intended for tests that need an exact
// count of disk writes; production callers should not depend on it.
func (w *Writer) FlushCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushCount
}

// NewWriter creates a Writer that will maintain an ATIF file at filePath.
// The trajectory header is initialized from meta but the file is not written
// until the first AppendEvent call.
func NewWriter(filePath string, meta SessionMeta) *Writer {
	w := &Writer{
		filePath:    filePath,
		stepCounter: 1,
		now:         time.Now,
	}
	w.trajectory = Trajectory{
		SchemaVersion: SchemaVersion,
		SessionID:     meta.SessionID,
		Agent: AgentInfo{
			Name:      meta.AgentName,
			Version:   meta.Version,
			ModelName: meta.Model,
		},
	}
	if meta.WorkDir != "" {
		w.trajectory.Agent.Extra = map[string]any{"work_dir": meta.WorkDir}
	}
	return w
}

// SetModel updates the model named in the trajectory header. A session is
// created before its model is known, so the header starts as a placeholder
// and is corrected here. The change reaches the file with the next flush.
func (w *Writer) SetModel(model string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.trajectory.Agent.ModelName = model
}

// SetVersion updates the agent version named in the trajectory header.
func (w *Writer) SetVersion(version string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.trajectory.Agent.Version = version
}

// AppendEvent converts a session event into ATIF step(s) and appends them
// to the trajectory. A tool call or tool result written less than
// flushInterval after the last flush waits for the next one; every other
// event rewrites the file. Nothing is lost if the process dies in
// between: the trajectory is derived from the session's event log and is
// rebuilt from it on the next load.
// Returns nil if the event produces no steps (e.g., empty or partial events).
func (w *Writer) AppendEvent(event *session.Event) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	steps := ConvertEvent(event, w.stepCounter)
	if len(steps) == 0 {
		return nil
	}

	w.append(steps)

	// Only a tool call or a tool result is certain to be followed by another
	// event, so only those may wait. TurnComplete is no guide here: the runner
	// sets it on every model response, including the ones that call tools.
	midTurn := len(steps[0].ToolCalls) > 0 || steps[0].Observation != nil
	if midTurn && w.now().Sub(w.lastFlush) < flushInterval {
		return nil
	}
	return w.flush()
}

// append adds steps to the trajectory and their usage to its final metrics.
func (w *Writer) append(steps []Step) {
	w.trajectory.Steps = append(w.trajectory.Steps, steps...)
	w.stepCounter += len(steps)
	for _, step := range steps {
		if step.Metrics == nil {
			continue
		}
		if w.trajectory.FinalMetrics == nil {
			w.trajectory.FinalMetrics = &Metrics{}
		}
		w.trajectory.FinalMetrics.PromptTokens += step.Metrics.PromptTokens
		w.trajectory.FinalMetrics.CompletionTokens += step.Metrics.CompletionTokens
		w.trajectory.FinalMetrics.CachedTokens += step.Metrics.CachedTokens
	}
}

// AppendEvents converts each session event into ATIF step(s) and appends them
// to the trajectory, then flushes the accumulated trajectory to disk exactly
// once at the end. Use this for batch loads (e.g., replaying a session from
// disk) where per-event flushing would do O(n) full-file rewrites for n
// events. For live appends, prefer AppendEvent, which flushes per event to
// preserve crash-safety of committed events.
//
// Returns nil if every event in the slice produces no steps (no file is
// written in that case). A per-event conversion error is logged via the
// returned error aggregated from the first failing event; the remaining
// events are still processed, matching the best-effort semantics of the
// previous per-event replay loop in internal/session/store.go.
func (w *Writer) AppendEvents(events []*session.Event) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	flushed := false
	var firstErr error
	for _, event := range events {
		steps := ConvertEvent(event, w.stepCounter)
		if len(steps) == 0 {
			continue
		}
		w.append(steps)
		flushed = true
	}
	if !flushed {
		return firstErr
	}
	if err := w.flush(); err != nil {
		return fmt.Errorf("atif: batch flush: %w", err)
	}
	return firstErr
}

// SetSubagentRef sets the subagent_trajectory_ref on the observation result
// whose source_call_id matches toolCallID. This is called after a subagent
// completes to link its trajectory into the parent.
func (w *Writer) SetSubagentRef(toolCallID string, refPath string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	for i := len(w.trajectory.Steps) - 1; i >= 0; i-- {
		step := &w.trajectory.Steps[i]
		if step.Observation == nil {
			continue
		}
		for j := range step.Observation.Results {
			if step.Observation.Results[j].SourceCallID == toolCallID {
				step.Observation.Results[j].SubagentTrajectoryRef = refPath
				return
			}
		}
	}
}

// StepCount returns the number of steps in the trajectory.
func (w *Writer) StepCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.trajectory.Steps)
}

// Close writes any steps still waiting for a flush. It is safe to call
// multiple times.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.trajectory.Steps) == 0 {
		return nil
	}
	return w.flush()
}

// flush atomically writes the trajectory JSON to disk via a temp file and rename.
// The caller must hold w.mu.
func (w *Writer) flush() error {
	data, err := json.MarshalIndent(w.trajectory, "", "  ")
	if err != nil {
		return fmt.Errorf("atif: marshal trajectory: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(w.filePath)
	tmp, err := os.CreateTemp(dir, ".atif-*.tmp")
	if err != nil {
		return fmt.Errorf("atif: create temp file: %w", err)
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("atif: write temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("atif: close temp file: %w", err)
	}

	if err := os.Rename(tmpName, w.filePath); err != nil {
		// Fall back to direct write if rename fails (e.g., cross-device).
		if writeErr := os.WriteFile(w.filePath, data, 0o644); writeErr != nil {
			os.Remove(tmpName)
			return fmt.Errorf("atif: rename failed (%w), direct write also failed: %w", err, writeErr)
		}
		os.Remove(tmpName)
	}

	w.flushCount++
	w.lastFlush = w.now()
	return nil
}
