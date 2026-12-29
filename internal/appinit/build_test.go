package appinit

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	adkagent "google.golang.org/adk/v2/agent"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/config"
	piotel "github.com/dimetron/pi-go/internal/otel"
	"github.com/dimetron/pi-go/internal/tools"
)

// stubCtx is the smallest agent.Context the real chain needs: the tracing stage
// reads the function-call id and the span parent off it.
type stubCtx struct {
	adkagent.Context
	ctx context.Context
}

func (c stubCtx) Deadline() (time.Time, bool) { return c.ctx.Deadline() }
func (c stubCtx) Done() <-chan struct{}       { return c.ctx.Done() }
func (c stubCtx) Err() error                  { return c.ctx.Err() }
func (c stubCtx) Value(k any) any             { return c.ctx.Value(k) }
func (stubCtx) FunctionCallID() string        { return "fc-1" }
func (stubCtx) InvocationID() string          { return "inv-1" }

func newSandboxAndSup(t *testing.T) (*tools.Sandbox, *tools.BashSupervisor) {
	t.Helper()
	sb, _, err := NewSandbox(t.TempDir(), "")
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	sup := tools.NewBashSupervisor()
	t.Cleanup(sup.KillAll)
	return sb, sup
}

func toolNames(ts []adktool.Tool) map[string]bool {
	out := map[string]bool{}
	for _, tl := range ts {
		out[tl.Name()] = true
	}
	return out
}

func TestBuild_RequiresSandboxAndSupervisor(t *testing.T) {
	if _, err := Build(Options{}); err == nil {
		t.Fatal("Build with no sandbox succeeded")
	}
}

func TestBuild_ToolListAndComposedChain(t *testing.T) {
	sb, sup := newSandboxAndSup(t)
	extra := &namedToolStub{name: "extra-tool"}

	rt, err := Build(Options{
		Config:     config.Config{},
		Provider:   "anthropic",
		Sandbox:    sb,
		BashSup:    sup,
		ExtraTools: []adktool.Tool{extra},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	names := toolNames(rt.Tools)
	for _, want := range []string{"read", "write", "edit", "bash", "extra-tool"} {
		if !names[want] {
			t.Errorf("tool %q missing from the built list", want)
		}
	}
	if len(rt.AfterTool) != 1 {
		t.Errorf("after-tool chain has %d entries, want 1 composed callback", len(rt.AfterTool))
	}
	if len(rt.BeforeTool) == 0 || len(rt.BeforeModel) == 0 || len(rt.AfterModel) == 0 {
		t.Error("before-tool, before-model and after-model chains must all be wired")
	}
	if rt.Deduper == nil || rt.CompactMetrics == nil {
		t.Error("Deduper and CompactMetrics must be exposed for the auto-compact hook and gauge")
	}
}

// The memory stage runs last, so it must see the compacted result; and the
// reporter (ACP stream proxy) must see every call.
func TestBuildCallbacks_StageOrderAndReporter(t *testing.T) {
	sb, _ := newSandboxAndSup(t)

	var seenByMemory map[string]any
	memory := func(_ adkagent.Context, _ adktool.Tool, _, result map[string]any, _ error) (map[string]any, error) {
		seenByMemory = result
		return result, nil
	}
	rep := &recordingReporter{}
	cb := BuildCallbacks(CallbackOptions{Provider: "anthropic", Sandbox: sb, Memory: memory, Reporter: rep})

	ctx := stubCtx{ctx: context.Background()}
	tl := &namedToolStub{name: "git-file-diff"}
	args := map[string]any{"file": "big.go"}
	for _, b := range cb.BeforeTool {
		if _, err := b(ctx, tl, args); err != nil {
			t.Fatal(err)
		}
	}
	out, err := cb.AfterTool[0](ctx, tl, args, bigDiff("alpha"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.starts != 1 || rep.ends != 1 {
		t.Errorf("reporter saw %d starts, %d ends; want 1 and 1", rep.starts, rep.ends)
	}
	if got, _ := seenByMemory["diff"].(string); !strings.Contains(got, "omitted") {
		t.Errorf("memory stage did not see the compacted result: %q", truncateForErr(got, 120))
	}
	if got, _ := out["diff"].(string); !strings.Contains(got, "omitted") {
		t.Errorf("chain result is not compacted: %q", truncateForErr(got, 120))
	}
}

func TestBuildCallbacks_TracingSpanOpensAndCloses(t *testing.T) {
	piotel.Tracer("appinit-test") // let the one-time provider init run first
	rec := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	sb, _ := newSandboxAndSup(t)
	cb := BuildCallbacks(CallbackOptions{Provider: "anthropic", Sandbox: sb})
	ctx := stubCtx{ctx: context.Background()}
	tl := &namedToolStub{name: "read"}
	for _, b := range cb.BeforeTool {
		_, _ = b(ctx, tl, nil)
	}
	_, _ = cb.AfterTool[0](ctx, tl, nil, map[string]any{"content": "x"}, nil)

	ended := rec.Ended()
	if len(ended) != 1 || ended[0].Name() != "execute_tool read" {
		t.Fatalf("ended spans = %v, want one \"execute_tool read\"", ended)
	}
}

type recordingReporter struct{ starts, ends int }

func (r *recordingReporter) OnToolStart(context.Context, string, map[string]any) (string, error) {
	r.starts++
	return "acp-1", nil
}

func (r *recordingReporter) OnToolEnd(context.Context, string, map[string]any, any, error) error {
	r.ends++
	return nil
}

// bigDiff is a git-file-diff result with a long shared head and a tail that
// differs per tag and sits past the compaction cap.
func bigDiff(tag string) map[string]any {
	var b strings.Builder
	b.WriteString("diff --git a/big.go b/big.go\n--- a/big.go\n+++ b/big.go\n@@ -1,9000 +1,9000 @@\n")
	for range 300 {
		b.WriteString("-shared line padded with body to add bytes\n+shared line padded with body to add bytes\n")
	}
	for range 4000 {
		b.WriteString("-" + tag + " line\n+" + tag + " line\n")
	}
	return map[string]any{"file": "big.go", "diff": b.String(), "lines_added": 4300}
}
