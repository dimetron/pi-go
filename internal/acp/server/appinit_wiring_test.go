package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	adkagent "google.golang.org/adk/v2/agent"
	adksession "google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/dimetron/pi-go/internal/config"
	piotel "github.com/dimetron/pi-go/internal/otel"
	"github.com/dimetron/pi-go/internal/testenv"
)

// These tests pin the fix that motivated appinit: an ACP/A2A session ran with
// only the hooks, LSP and stream-proxy callbacks, and silently lacked tracing,
// dedup, the compactor and memory recording that the CLI and TUI had.

type acpToolCtx struct {
	adkagent.Context
	ctx context.Context
}

func (c acpToolCtx) Deadline() (time.Time, bool) { return c.ctx.Deadline() }
func (c acpToolCtx) Done() <-chan struct{}       { return c.ctx.Done() }
func (c acpToolCtx) Err() error                  { return c.ctx.Err() }
func (c acpToolCtx) Value(k any) any             { return c.ctx.Value(k) }
func (acpToolCtx) FunctionCallID() string        { return "fc-acp" }
func (acpToolCtx) InvocationID() string          { return "inv-acp" }

type acpNamedTool struct{ name string }

func (n *acpNamedTool) Name() string        { return n.name }
func (n *acpNamedTool) Description() string { return "" }
func (n *acpNamedTool) IsLongRunning() bool { return false }

var _ adktool.Tool = (*acpNamedTool)(nil)

func acpBigDiff(tag string) map[string]any {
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

func newWiredSession(t *testing.T) *sessionResources {
	t.Helper()
	home := t.TempDir()
	testenv.SetHome(t, home)
	cwd := t.TempDir()

	piotel.Tracer("acp-wiring-test") // let the one-time provider init run first
	_, span := otel.Tracer("acp-wiring-test").Start(context.Background(), "test")
	t.Cleanup(func() { span.End() })

	on := true
	cfg := config.Config{Memory: &config.MemoryConfig{Enabled: &on, DBPath: home + "/mem.db"}}
	res, err := buildSessionResources(context.Background(), RuntimeConfig{}, cfg, adksession.InMemoryService(), PromptTurn{CWD: cwd}, cwd, "anthropic", nil, span)
	if err != nil {
		t.Fatalf("buildSessionResources: %v", err)
	}
	t.Cleanup(res.cleanup)
	return res
}

func TestACPSession_HasComposedChainWithDedupAndCompactor(t *testing.T) {
	res := newWiredSession(t)
	rt := res.runtime

	if len(rt.AfterTool) != 1 {
		t.Fatalf("after-tool chain has %d entries, want 1 composed callback", len(rt.AfterTool))
	}
	if rt.Deduper == nil || rt.CompactMetrics == nil {
		t.Fatal("ACP session has no deduper/compactor metrics: the chain is not the shared one")
	}
	if rt.Run == nil || rt.Run.Hub == nil {
		t.Error("ACP session has no run Hub: the step budget, steering and truncation guard are off")
	}
	if len(rt.BeforeModel) == 0 || len(rt.AfterModel) == 0 {
		t.Error("ACP session lacks the LLM tracing callbacks")
	}

	ctx := acpToolCtx{ctx: context.Background()}
	tl := &acpNamedTool{name: "git-file-diff"}
	args := map[string]any{"file": "big.go"}
	run := func(r map[string]any) map[string]any {
		out, err := rt.AfterTool[0](ctx, tl, args, r, nil)
		if err != nil || out == nil {
			return r
		}
		return out
	}

	first := run(acpBigDiff("alpha"))
	if got, _ := first["diff"].(string); !strings.Contains(got, "omitted") {
		t.Errorf("ACP result was not compacted: %.120q", got)
	}
	run(acpBigDiff("charlie"))
	repeat := run(acpBigDiff("charlie"))
	if got, _ := repeat["diff"].(string); !strings.Contains(got, "identical to the result") {
		t.Errorf("ACP did not dedup an identical repeat: %.120q", got)
	}
}

func TestACPSession_TracesToolCalls(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	piotel.Tracer("acp-wiring-test")
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	res := newWiredSession(t)
	ctx := acpToolCtx{ctx: context.Background()}
	tl := &acpNamedTool{name: "read"}
	for _, b := range res.runtime.BeforeTool {
		_, _ = b(ctx, tl, nil)
	}
	_, _ = res.runtime.AfterTool[0](ctx, tl, nil, map[string]any{"content": "x"}, nil)

	for _, s := range rec.Ended() {
		if s.Name() == "execute_tool read" {
			return
		}
	}
	t.Fatalf("no execute_tool span ended; spans: %d", len(rec.Ended()))
}

func TestACPSession_RecordsMemoryObservations(t *testing.T) {
	res := newWiredSession(t)
	if res.memory.store == nil || res.memory.recorder == nil {
		t.Fatal("ACP session has no memory store/recorder")
	}
	res.memory.arm(context.Background(), "acp-sess-1")

	ctx := acpToolCtx{ctx: context.Background()}
	_, err := res.runtime.AfterTool[0](ctx, &acpNamedTool{name: "read"}, map[string]any{"path": "a.go"}, map[string]any{"content": "package a"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		obs, err := res.memory.store.SessionObservations(context.Background(), "acp-sess-1")
		if err == nil && len(obs) > 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no observation reached the memory store for the ACP session")
}
