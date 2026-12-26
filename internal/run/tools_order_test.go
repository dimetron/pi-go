package run_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
)

// Two writes in one reply must both apply, in call order. The recorder's
// counter is deliberately unsynchronised, so a parallel batch is a data race the
// -race run reports and a lost update the assertion catches.
func TestMutatingBatchRunsSequentiallyInCallOrder(t *testing.T) {
	for i := range 100 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			rec := &runtest.Recorder{Hold: time.Millisecond, Unsafe: true}
			r := newRig(t, rigOpts{
				steps: runtest.Script(runtest.Call("write", "a", "b"), runtest.Reply("done")),
				tools: []tool.Tool{rec.Tool(t, "write")},
			})
			r.run("go")
			if rec.Racy != 2 {
				t.Fatalf("counter = %d, want 2: a write was lost", rec.Racy)
			}
			if !slices.Equal(rec.Ran, []string{"a", "b"}) || rec.MaxLive != 1 {
				t.Fatalf("ran %v, max live %d", rec.Ran, rec.MaxLive)
			}
		})
	}
}

func TestReadOnlyBatchRunsInParallel(t *testing.T) {
	rec := &runtest.Recorder{Hold: 80 * time.Millisecond}
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Call("read", "a", "b", "c"), runtest.Reply("done")),
		tools: []tool.Tool{rec.Tool(t, "read")},
	})
	start := time.Now()
	r.run("go")
	if rec.MaxLive < 2 {
		t.Errorf("max live = %d, want the read-only batch to overlap", rec.MaxLive)
	}
	if d := time.Since(start); d > 220*time.Millisecond {
		t.Errorf("3 reads of 80ms took %v: they ran one by one", d)
	}
	if len(rec.Ran) != 3 {
		t.Errorf("ran %v, want every call exactly once", rec.Ran)
	}
}

func TestParallelBatchIsLimitedToEight(t *testing.T) {
	rec := &runtest.Recorder{Hold: 30 * time.Millisecond}
	ids := make([]string, 20)
	for i := range ids {
		ids[i] = fmt.Sprintf("c%d", i)
	}
	r := newRig(t, rigOpts{
		steps: runtest.Script(runtest.Call("read", ids...), runtest.Reply("done")),
		tools: []tool.Tool{rec.Tool(t, "read")},
	})
	r.run("go")
	if rec.MaxLive > 8 || rec.MaxLive < 2 {
		t.Errorf("max live = %d, want 2..8", rec.MaxLive)
	}
	if len(rec.Ran) != 20 {
		t.Errorf("ran %d calls, want 20", len(rec.Ran))
	}
}

// A single mutating call in a batch of reads makes the whole batch sequential,
// and an unknown tool counts as mutating.
func TestOneMutatingCallSerializesTheBatch(t *testing.T) {
	for _, name := range []string{"edit", "mcp_unclassified"} {
		t.Run(name, func(t *testing.T) {
			read := &runtest.Recorder{Hold: 20 * time.Millisecond}
			other := &runtest.Recorder{Hold: 20 * time.Millisecond}
			r := newRig(t, rigOpts{
				steps: runtest.Script(
					runtest.CallNamed([2]string{"read", "r1"}, [2]string{name, "w1"}, [2]string{"read", "r2"}),
					runtest.Reply("done")),
				tools: []tool.Tool{read.Tool(t, "read"), other.Tool(t, name)},
			})
			r.run("go")
			if read.MaxLive > 1 || other.MaxLive > 1 {
				t.Errorf("max live read=%d other=%d", read.MaxLive, other.MaxLive)
			}
			if len(read.Ran) != 2 || len(other.Ran) != 1 {
				t.Errorf("ran read=%v other=%v", read.Ran, other.Ran)
			}
		})
	}
}

func TestEffectsOverride(t *testing.T) {
	if run.DefaultEffects("read") != run.ReadOnly || run.DefaultEffects("bash") != run.Mutates ||
		run.DefaultEffects("never-heard-of-it") != run.Mutates {
		t.Fatal("default classification wrong")
	}
	hub := run.NewHub(run.HubConfig{Effects: func(string) run.Effect { return run.ReadOnly }})
	rec := &runtest.Recorder{Hold: 60 * time.Millisecond}
	r := newRig(t, rigOpts{
		hub:   hub,
		steps: runtest.Script(runtest.Call("my_tool", "a", "b"), runtest.Reply("done")),
		tools: []tool.Tool{rec.Tool(t, "my_tool")},
	})
	r.run("go")
	if rec.MaxLive < 2 {
		t.Errorf("an adapter-classified read-only tool should overlap; max live = %d", rec.MaxLive)
	}
}

// One Hub serves many sessions; their budgets and batches do not mix.
func TestOneHubServesTwoSessions(t *testing.T) {
	hub := run.NewHub(run.HubConfig{})
	var rigs [2]*rig
	for i := range rigs {
		rec := &runtest.Recorder{}
		rigs[i] = newRig(t, rigOpts{hub: hub, maxSteps: 3 + i,
			steps: runtest.Script(runtest.Call("work", "x")),
			tools: []tool.Tool{rec.Tool(t, "work")}})
	}
	for _, r := range rigs {
		r.submit("go")
	}
	for _, r := range rigs {
		r.waitEnd(1)
	}
	for i, r := range rigs {
		if got, want := r.agent.Model.Calls(), 3+i; got != want {
			t.Errorf("session %d made %d model calls, want its own budget %d", i, got, want)
		}
	}
}
