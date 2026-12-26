package appinit

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/memory"
	"github.com/dimetron/pi-go/internal/subagent"
)

// MemoryDrainTimeout bounds the memory worker's drain at session end.
//
// It is larger than 5s because draining is the only step that can be slow:
// with the default model-free compressor each queued observation is a local
// insert, but a host configured for subagent compression pays a child process
// per observation, and a shorter budget abandons the tail of the session. A
// timeout is not fatal but it suppresses the summary.
const MemoryDrainTimeout = 60 * time.Second

// SessionSummaryTimeout bounds the end-of-session summary: one model call. It
// is a hard bound, not an open wait — this runs on the exit path, so a provider
// that never answers must not hold the process open.
const SessionSummaryTimeout = 20 * time.Second

// MemoryConfigFrom overlays the configured memory settings on the defaults.
func MemoryConfigFrom(cfg config.Config) config.MemoryConfig {
	memCfg := config.MemoryDefaults()
	if cfg.Memory == nil {
		return memCfg
	}
	if cfg.Memory.DBPath != "" {
		memCfg.DBPath = cfg.Memory.DBPath
	}
	if cfg.Memory.TokenBudget > 0 {
		memCfg.TokenBudget = cfg.Memory.TokenBudget
	}
	if cfg.Memory.MaxPending > 0 {
		memCfg.MaxPending = cfg.Memory.MaxPending
	}
	if cfg.Memory.LookbackHours > 0 {
		memCfg.LookbackHours = cfg.Memory.LookbackHours //nolint:govet // reserved for future use
	}
	return memCfg
}

// MemoryEnabled reports whether the observation memory subsystem is on:
// default-on, switched off by the front end's flag or by config.
func MemoryEnabled(cfg config.Config, off bool) bool {
	return !off && (cfg.Memory == nil || cfg.Memory.Enabled == nil || *cfg.Memory.Enabled)
}

// MemoryDBPath returns the configured database path, or the default under
// ~/.pi-go/memory. Empty when no home directory is known.
func MemoryDBPath(memCfg config.MemoryConfig) string {
	if memCfg.DBPath != "" {
		return memCfg.DBPath
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".pi-go", "memory", "claude-mem.db")
}

// MemoryRecorder records each successful tool call as a raw observation. It is
// created when the callbacks are wired, before any session exists, and armed
// with SetReady once the session and worker do. Until then it is inert.
type MemoryRecorder struct {
	mu            sync.RWMutex
	project       string
	excludedTools map[string]bool
	sessionID     string
	worker        *memory.Worker
}

// NewMemoryRecorder returns an inert recorder filing observations under project.
func NewMemoryRecorder(cfg config.Config, project string) *MemoryRecorder {
	excluded := make(map[string]bool)
	if cfg.Memory != nil {
		for _, name := range cfg.Memory.ExcludedTools {
			excluded[name] = true
		}
	}
	return &MemoryRecorder{project: project, excludedTools: excluded}
}

// SetReady arms the recorder.
func (r *MemoryRecorder) SetReady(sessionID string, worker *memory.Worker) {
	r.mu.Lock()
	r.sessionID = sessionID
	r.worker = worker
	r.mu.Unlock()
}

// AfterTool is the after-tool stage. It never changes the result.
func (r *MemoryRecorder) AfterTool(_ adkagent.Context, t adktool.Tool, args, result map[string]any, toolErr error) (map[string]any, error) {
	if toolErr != nil {
		return result, nil //nolint:nilerr // a failed call is passed through, not recorded
	}
	name := t.Name()
	r.mu.RLock()
	worker, sessionID, project := r.worker, r.sessionID, r.project
	excluded := r.excludedTools[name]
	r.mu.RUnlock()
	if worker == nil || sessionID == "" || excluded {
		return result, nil
	}
	worker.Enqueue(memory.RawObservation{
		SessionID:  sessionID,
		Project:    project,
		ToolName:   name,
		ToolInput:  args,
		ToolOutput: result,
		Timestamp:  time.Now(),
	})
	return result, nil
}

// ArmMemorySession opens the memory session row and publishes the session ID
// the end-of-session summary is written under. A nil store is a no-op.
func ArmMemorySession(ctx context.Context, store memory.Store, sessionID, project string, memSessionID *string) {
	if store == nil {
		return
	}
	*memSessionID = sessionID
	_ = store.CreateSession(ctx, &memory.Session{
		SessionID: sessionID,
		Project:   project,
		StartedAt: time.Now(),
		Status:    "active",
	})
}

// OpenMemory opens the observation store and starts its background worker.
// Memory is best-effort: every failure downgrades to "no memory" with a
// warning, and the returned closer is always safe to defer.
//
// On close it drains the worker, then writes one session summary for the
// session read through sessionID and closes the store. The order is
// load-bearing: draining moves the session's queued tool calls into the store,
// so a summary read before it would describe a prefix of the session. The
// store must outlive the summary. A nil llm or an empty session skips the
// summary. sessionID is a pointer because the session is created after this
// call; the closer runs at exit, by which point it is set.
func OpenMemory(ctx context.Context, cfg config.Config, off bool, orch *subagent.Orchestrator, llm adkmodel.LLM, sessionID *string, project string) (memory.Store, *memory.Worker, func()) {
	noop := func() {}
	if !MemoryEnabled(cfg, off) {
		return nil, nil, noop
	}

	memCfg := MemoryConfigFrom(cfg)
	dbPath := MemoryDBPath(memCfg)

	memDB, err := memory.OpenDB(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pi-go: warning: memory system disabled: %v\n", err)
		return nil, nil, noop
	}

	compressorName, known := cfg.ResolveCompressor()
	if !known {
		slog.Warn("memory: unknown compressor in config, using default",
			"configured", cfg.Memory.Compressor, "using", compressorName)
	}

	store := memory.NewSQLiteStore(memDB)
	worker := memory.NewWorker(store, memory.NewCompressor(compressorName, orch), memCfg.MaxPending)
	worker.Start(ctx)

	summarizer := memory.NewSessionSummarizer(store, llm)

	return store, worker, func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), MemoryDrainTimeout)
		drainErr := worker.Shutdown(shutdownCtx)
		cancel()

		SummarizeSessionAfterDrain(SummarizeParams{
			Store:      store,
			Summarizer: summarizer,
			SessionID:  derefString(sessionID),
			Project:    project,
			Log:        slog.Default(),
		}, drainErr, llm != nil)

		_ = store.Close()
	}
}

// SummarizeParams bundles the inputs to SummarizeSessionAfterDrain.
type SummarizeParams struct {
	Store      memory.Store
	Summarizer *memory.SessionSummarizer
	SessionID  string
	Project    string
	Log        *slog.Logger
}

// derefString reads a string through a pointer, treating nil as empty.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// SummarizeSessionAfterDrain writes the end-of-session summary, but only when
// the worker drained cleanly: a drain timeout means the worker may still be
// storing, so a summary taken now would describe a prefix of the session and
// read as complete. That is reported and skipped.
func SummarizeSessionAfterDrain(p SummarizeParams, drainErr error, modelAvailable bool) {
	if drainErr != nil {
		p.Log.Warn("memory: drain timed out; skipping session summary",
			"error", drainErr, "budget", MemoryDrainTimeout)
		return
	}
	if !modelAvailable || p.SessionID == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), SessionSummaryTimeout)
	defer cancel()
	if err := p.Summarizer.SummarizeSession(ctx, p.SessionID, p.Project); err != nil {
		// Best-effort: must not fail the shutdown that follows.
		p.Log.Warn("memory: session summary failed",
			"session", p.SessionID, "error", err)
		return
	}
	p.Log.Info("memory: session summary written", "session", p.SessionID)
}
