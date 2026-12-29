package guardrail

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

// While another process holds the lock, a tracker counts its own spend but
// leaves the file alone; the spend reaches the file with the next write.
func TestUsageIsKeptWhileTheLockIsHeld(t *testing.T) {
	old := lockTimeout
	lockTimeout = 20 * time.Millisecond
	t.Cleanup(func() { lockTimeout = old })
	path := filepath.Join(t.TempDir(), "usage.json")
	tr := NewWithPath(0, path)
	if err := tr.Add(100, 10); err != nil {
		t.Fatal(err)
	}

	lk := flock.New(path + ".lock")
	if err := lk.Lock(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := tr.AddWithCache(10, 1, 4); err != nil {
			t.Fatal(err)
		}
	}
	if err := tr.Check(); err != nil {
		t.Fatal(err)
	}
	if got := tr.TotalUsed(); got != 132 {
		t.Errorf("own total = %d, want 132", got)
	}
	if got := NewWithPath(0, path).TotalUsed(); got != 110 {
		t.Errorf("the file was written without the lock: %d, want 110", got)
	}
	if err := lk.Unlock(); err != nil {
		t.Fatal(err)
	}

	// Another process spends too; nothing may be lost or counted twice.
	if err := NewWithPath(0, path).Add(1000, 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := tr.Add(1, 0); err != nil {
			t.Fatal(err)
		}
	}
	got := NewWithPath(0, path).Current()
	if got.TotalTokens() != 1134 || got.Requests != 6 || got.CachedInputTokens != 8 {
		t.Errorf("file = %+v, want 1134 tokens, 6 requests, 8 cached", got)
	}
}
