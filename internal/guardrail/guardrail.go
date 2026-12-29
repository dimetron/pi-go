// Package guardrail tracks daily token usage and enforces limits.
package guardrail

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

// DefaultMaxDailyTokens is the default daily token limit.
const DefaultMaxDailyTokens = 50000000

// Usage tracks token consumption for the current day.
type Usage struct {
	Date         string `json:"date"`          // YYYY-MM-DD
	InputTokens  int64  `json:"input_tokens"`  // total prompt tokens (includes cached)
	OutputTokens int64  `json:"output_tokens"` // total completion tokens
	Requests     int64  `json:"requests"`      // number of LLM calls

	// CachedInputTokens is the portion of InputTokens served from a provider
	// prompt cache. Providers bill these at a steep discount (Anthropic: 0.1x),
	// so InputTokens alone overstates cost whenever caching is active.
	//
	// Cache *write* tokens are not broken out separately: the genai usage
	// metadata has no field for them, so they remain folded into the
	// non-cached remainder. Writes bill at 1.25x, so the fresh-token figure
	// is a slight underestimate of true cost when a cache is first populated.
	CachedInputTokens int64 `json:"cached_input_tokens"`
}

// TotalTokens returns the combined input + output token count.
func (u *Usage) TotalTokens() int64 {
	return u.InputTokens + u.OutputTokens
}

// FreshInputTokens returns prompt tokens that were not served from cache.
func (u *Usage) FreshInputTokens() int64 {
	fresh := u.InputTokens - u.CachedInputTokens
	if fresh < 0 {
		return 0
	}
	return fresh
}

// CacheHitRate returns the share of prompt tokens served from cache (0-100).
// Returns 0 when no prompt tokens have been recorded.
func (u *Usage) CacheHitRate() float64 {
	if u.InputTokens <= 0 {
		return 0
	}
	return float64(u.CachedInputTokens) / float64(u.InputTokens) * 100
}

// Tracker tracks daily token usage and enforces a configurable limit.
type Tracker struct {
	mu       sync.Mutex
	usage    Usage
	limit    int64  // max total tokens per day (0 = unlimited)
	filePath string // persistence path

	// unsaved is what this process recorded but could not write to the usage
	// file (the lock was held too long, or the write failed). It is counted in
	// usage and goes out with the next successful write.
	unsaved Usage

	// Session context window tracking.
	lastPromptTokens  int64 // most recent PromptTokenCount from LLM response
	lastCachedTokens  int64 // most recent CachedContentTokenCount from LLM response
	contextWindowSize int64 // model's context window size (0 = unknown)

	// cachePrefixTokens is the stable, already-cached prefix of the current
	// session — system prompt, tool declarations, and initial context. It is
	// the baseline subtracted under the BodyAfterPrefix compaction scope.
	cachePrefixTokens int64
}

// New creates a tracker with the given daily token limit.
// It loads any existing usage for today from ~/.pi-go/usage.json.
func New(maxDailyTokens int64) *Tracker {
	t := &Tracker{
		limit: maxDailyTokens,
	}

	home, err := os.UserHomeDir()
	if err == nil {
		t.filePath = filepath.Join(home, ".pi-go", "usage.json")
	}

	t.load()
	return t
}

// NewWithPath creates a tracker with a custom file path (for testing).
func NewWithPath(maxDailyTokens int64, path string) *Tracker {
	t := &Tracker{
		limit:    maxDailyTokens,
		filePath: path,
	}
	t.load()
	return t
}

// Add records token usage from an LLM response.
// Returns an error if the daily limit would be exceeded.
func (t *Tracker) Add(inputTokens, outputTokens int32) error {
	return t.AddWithCache(inputTokens, outputTokens, 0)
}

// AddWithCache records token usage from an LLM response, separating the
// portion of inputTokens that the provider served from its prompt cache.
// cachedTokens must be a subset of inputTokens; providers report the prompt
// count inclusive of cache reads.
//
// Returns an error if the daily limit would be exceeded.
func (t *Tracker) AddWithCache(inputTokens, outputTokens, cachedTokens int32) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	// The usage file is shared with every other pi process (subagents included),
	// so the check and the write both happen under an inter-process lock, on the
	// totals just re-read from disk.
	var limitErr error
	t.withFileLock(func(locked bool) {
		t.refresh()
		if t.limit > 0 {
			projected := t.usage.TotalTokens() + int64(inputTokens) + int64(outputTokens)
			if projected > t.limit {
				limitErr = &LimitExceededError{
					Limit: t.limit,
					Used:  t.usage.TotalTokens(),
					Asked: int64(inputTokens) + int64(outputTokens),
				}
				return
			}
		}
		t.recordLocked(inputTokens, outputTokens, cachedTokens)
		// Without the lock another process may be between its read and its
		// write, and one of the two updates would be lost: keep ours for later.
		if locked && t.save() {
			t.unsaved = Usage{}
			return
		}
		t.unsaved.add(Usage{
			InputTokens: int64(inputTokens), OutputTokens: int64(outputTokens),
			CachedInputTokens: max(0, int64(cachedTokens)), Requests: 1,
		})
	})
	return limitErr
}

func (u *Usage) add(d Usage) {
	u.InputTokens += d.InputTokens
	u.OutputTokens += d.OutputTokens
	u.CachedInputTokens += d.CachedInputTokens
	u.Requests += d.Requests
}

// recordLocked adds one request to the in-memory totals. Must hold mu.
func (t *Tracker) recordLocked(inputTokens, outputTokens, cachedTokens int32) {
	t.usage.InputTokens += int64(inputTokens)
	t.usage.OutputTokens += int64(outputTokens)
	if cachedTokens > 0 {
		t.usage.CachedInputTokens += int64(cachedTokens)
	}
	t.usage.Requests++
	// Track the latest prompt token count for context window display.
	if inputTokens > 0 {
		t.lastPromptTokens = int64(inputTokens)
		t.lastCachedTokens = int64(cachedTokens)
		// The first request of a context window establishes the stable prefix
		// baseline — system prompt, tool declarations, initial context.
		if t.cachePrefixTokens == 0 {
			t.cachePrefixTokens = int64(inputTokens)
		}
	}
}

// Check returns an error if the daily limit is already exceeded. It re-reads
// the shared usage file under the lock, so spend by other processes counts.
func (t *Tracker) Check() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.withFileLock(func(bool) { t.refresh() })

	if t.limit > 0 && t.usage.TotalTokens() >= t.limit {
		return &LimitExceededError{
			Limit: t.limit,
			Used:  t.usage.TotalTokens(),
		}
	}
	return nil
}

// Current returns the current usage snapshot.
func (t *Tracker) Current() Usage {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureToday()
	return t.usage
}

// Limit returns the configured daily token limit.
func (t *Tracker) Limit() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.limit
}

// SetLimit updates the daily token limit.
func (t *Tracker) SetLimit(limit int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.limit = limit
}

// Remaining returns how many tokens are left today.
// Returns -1 if unlimited.
func (t *Tracker) Remaining() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureToday()

	if t.limit <= 0 {
		return -1
	}
	rem := t.limit - t.usage.TotalTokens()
	if rem < 0 {
		return 0
	}
	return rem
}

// CachedTokensToday returns prompt tokens served from cache today.
func (t *Tracker) CachedTokensToday() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureToday()
	return t.usage.CachedInputTokens
}

// CacheHitRateToday returns the share of today's prompt tokens served from
// cache (0-100). Returns 0 when no prompt tokens have been recorded.
func (t *Tracker) CacheHitRateToday() float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureToday()
	return t.usage.CacheHitRate()
}

// TotalUsed returns total tokens consumed today.
func (t *Tracker) TotalUsed() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureToday()
	return t.usage.TotalTokens()
}

// PercentUsed returns the percentage of daily limit consumed (0-100+).
// Returns 0 if unlimited.
func (t *Tracker) PercentUsed() float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureToday()

	if t.limit <= 0 {
		return 0
	}
	return float64(t.usage.TotalTokens()) / float64(t.limit) * 100
}

// ensureToday resets the counter if the date has changed. Must hold mu.
func (t *Tracker) ensureToday() {
	today := time.Now().Format("2006-01-02")
	if t.usage.Date != today {
		t.usage = Usage{Date: today}
		t.unsaved = Usage{}
	}
}

// refresh replaces the in-memory totals with the usage file's, if it holds
// today's, plus what this process has yet to write. Must hold mu. The file is
// replaced atomically, so reading it without the file lock is safe.
func (t *Tracker) refresh() {
	t.ensureToday()
	if t.load() {
		t.usage.add(t.unsaved)
	}
}

// withFileLock runs fn holding an exclusive lock on a sidecar of the usage
// file. The lock is flock(2) on Unix and LockFileEx on Windows (gofrs/flock),
// so it serializes pi processes on every platform. If the lock cannot be taken
// within a few seconds fn still runs, with locked false, and must not write the
// file: a stuck lock must not stop the agent.
func (t *Tracker) withFileLock(fn func(locked bool)) {
	if t.filePath == "" {
		fn(true)
		return
	}
	_ = os.MkdirAll(filepath.Dir(t.filePath), 0700)
	lk := flock.New(t.filePath + ".lock")
	ctx, cancel := context.WithTimeout(context.Background(), lockTimeout)
	defer cancel()
	ok, err := lk.TryLockContext(ctx, 5*time.Millisecond)
	locked := err == nil && ok
	if locked {
		defer func() { _ = lk.Unlock() }()
	}
	fn(locked)
}

// lockTimeout bounds the wait for the usage-file lock.
var lockTimeout = 5 * time.Second // a variable for tests

// load replaces the totals with the file's (zero when it holds another day) and
// reports whether it could read them.
func (t *Tracker) load() bool {
	if t.filePath == "" {
		return false
	}

	data, err := os.ReadFile(t.filePath)
	if err != nil {
		return false
	}

	var u Usage
	if json.Unmarshal(data, &u) != nil {
		return false
	}
	today := time.Now().Format("2006-01-02")
	if u.Date == today {
		t.usage = u
	} else {
		// Different day — start fresh.
		t.usage = Usage{Date: today}
	}
	return true
}

// save writes the totals and reports whether the file now holds them. Must
// hold the file lock.
func (t *Tracker) save() bool {
	if t.filePath == "" {
		return true
	}

	data, err := json.MarshalIndent(t.usage, "", "  ")
	if err != nil {
		return false
	}

	_ = os.MkdirAll(filepath.Dir(t.filePath), 0700)
	// Write to a temp file and rename, so a process that reads the file
	// without the lock (startup) never sees a half-written one.
	tmp := t.filePath + ".tmp"
	if os.WriteFile(tmp, data, 0600) != nil {
		return false
	}
	if os.Rename(tmp, t.filePath) != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}

// SetContextWindowSize sets the model's context window size for display.
func (t *Tracker) SetContextWindowSize(size int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.contextWindowSize = size
}

// ContextWindowSize returns the model's context window size.
func (t *Tracker) ContextWindowSize() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.contextWindowSize
}

// LastPromptTokens returns the most recent prompt token count from an LLM response.
// This represents how much of the context window is currently used.
func (t *Tracker) LastPromptTokens() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastPromptTokens
}

// SetLastPromptTokens overwrites the last-prompt-token baseline so the context
// gauge can reflect a freshly-compacted window without waiting for the next
// LLM response to overwrite it.
//
// A compaction pass knows the post-pass token count exactly (it just rewrote
// the events); pushing it back here makes that knowledge visible immediately
// instead of leaving the gauge stuck on the pre-compaction number for the
// duration of a turn.
//
// The cache-prefix baseline is also reset: the new window has, by definition,
// a new stable prefix, and any dedup pointers into the old prefix are stale.
// Pass 0 to clear the prefix without setting a new prompt count — useful when
// the caller knows the window is empty.
func (t *Tracker) SetLastPromptTokens(n int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n > 0 {
		t.lastPromptTokens = n
	}
	t.cachePrefixTokens = 0
	t.lastCachedTokens = 0
}

// ContextPercentUsed returns the percentage of the context window used (0-100+).
// Returns 0 if context window size is unknown.
func (t *Tracker) ContextPercentUsed() float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.contextWindowSize <= 0 || t.lastPromptTokens <= 0 {
		return 0
	}
	return float64(t.lastPromptTokens) / float64(t.contextWindowSize) * 100
}

// LastCachedTokens returns the cache-read token count of the most recent
// LLM response. Zero means the last request missed the prompt cache entirely.
func (t *Tracker) LastCachedTokens() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastCachedTokens
}

// CachePrefixTokens returns the stable prefix baseline for the current context
// window — the prompt size of the window's first request.
func (t *Tracker) CachePrefixTokens() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cachePrefixTokens
}

// BodyTokens returns the tokens accumulated after the stable cached prefix.
// This is the figure the BodyAfterPrefix compaction scope measures, so a large
// but fully-cached system prompt never pushes a session toward compaction.
func (t *Tracker) BodyTokens() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	body := t.lastPromptTokens - t.cachePrefixTokens
	if body < 0 {
		return 0
	}
	return body
}

// ResetContextWindow clears the per-window baselines. Call this after
// compaction installs a fresh context window, so the next request re-establishes
// the prefix baseline.
func (t *Tracker) ResetContextWindow() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cachePrefixTokens = 0
	t.lastPromptTokens = 0
	t.lastCachedTokens = 0
}

// LimitExceededError is returned when the daily token limit is reached.
type LimitExceededError struct {
	Limit int64
	Used  int64
	Asked int64
}

func (e *LimitExceededError) Error() string {
	if e.Asked > 0 {
		return fmt.Sprintf("daily token limit exceeded: used %d/%d, request needs ~%d more tokens",
			e.Used, e.Limit, e.Asked)
	}
	return fmt.Sprintf("daily token limit exceeded: used %d/%d tokens", e.Used, e.Limit)
}

// FormatUsage returns a human-readable usage summary.
func FormatUsage(u Usage, limit int64) string {
	total := u.TotalTokens()
	if limit <= 0 {
		return fmt.Sprintf("Today: %s tokens (%s in, %s out) · %d requests · unlimited%s",
			formatTokenCount(total), formatTokenCount(u.InputTokens), formatTokenCount(u.OutputTokens),
			u.Requests, formatCacheSuffix(u))
	}
	pct := float64(total) / float64(limit) * 100
	remaining := limit - total
	if remaining < 0 {
		remaining = 0
	}
	return fmt.Sprintf("Today: %s / %s tokens (%.0f%%) · %s in, %s out · %d requests · %s remaining%s",
		formatTokenCount(total), formatTokenCount(limit), pct,
		formatTokenCount(u.InputTokens), formatTokenCount(u.OutputTokens),
		u.Requests, formatTokenCount(remaining), formatCacheSuffix(u))
}

// formatCacheSuffix renders the cache-hit breakdown, or an explicit
// "no cache hits" marker once enough traffic has flowed to make the absence
// meaningful. Silence would be indistinguishable from caching working.
func formatCacheSuffix(u Usage) string {
	if u.InputTokens <= 0 {
		return ""
	}
	if u.CachedInputTokens <= 0 {
		if u.Requests < 2 {
			return ""
		}
		return " · cache: no hits"
	}
	return fmt.Sprintf(" · cache: %s read (%.0f%% of input), %s fresh",
		formatTokenCount(u.CachedInputTokens), u.CacheHitRate(),
		formatTokenCount(u.FreshInputTokens()))
}

func formatTokenCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}
