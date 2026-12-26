package guardrail

import (
	"path/filepath"
	"sync"
	"testing"
)

// Each Tracker stands in for one pi process: its own in-memory state, one
// shared usage file. Every Add must survive, so the total is exact.
func TestConcurrentTrackersMergeExactly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	const procs, adds = 8, 25

	var wg sync.WaitGroup
	for range procs {
		wg.Go(func() {
			tr := NewWithPath(0, path)
			for range adds {
				if err := tr.Add(10, 5); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()

	got := NewWithPath(0, path).Current()
	if want := int64(procs * adds); got.Requests != want {
		t.Errorf("Requests = %d, want %d", got.Requests, want)
	}
	if want := int64(procs * adds * 10); got.InputTokens != want {
		t.Errorf("InputTokens = %d, want %d", got.InputTokens, want)
	}
	if want := int64(procs * adds * 5); got.OutputTokens != want {
		t.Errorf("OutputTokens = %d, want %d", got.OutputTokens, want)
	}
}

// A tracker loaded before another process spent tokens must see that spend:
// both when it writes and when it checks the budget.
func TestStaleTrackerSeesOtherProcessUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	a := NewWithPath(100, path)
	b := NewWithPath(100, path)

	if err := a.Add(60, 0); err != nil {
		t.Fatal(err)
	}
	// b's memory still says 0 used. Its check must re-read the file.
	if err := b.Add(60, 0); err == nil {
		t.Fatal("b.Add exceeded the shared 100-token budget without error")
	}
	if err := b.Add(30, 0); err != nil {
		t.Fatal(err)
	}
	if got := NewWithPath(100, path).Current().InputTokens; got != 90 {
		t.Errorf("InputTokens = %d, want 90 (a's 60 + b's 30)", got)
	}
	if err := a.Add(20, 0); err == nil {
		t.Error("a.Add should see b's usage and refuse at 110 > 100")
	}
	if err := b.Check(); err != nil {
		t.Errorf("Check at 90/100 = %v, want nil", err)
	}
	if err := a.Add(10, 0); err != nil {
		t.Fatal(err)
	}
	if err := b.Check(); err == nil {
		t.Error("b.Check must re-read the file and report 100/100 used")
	}
}
