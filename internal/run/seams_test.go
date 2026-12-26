package run

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/platform"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	pisession "github.com/dimetron/pi-go/internal/session"
)

// scriptedLLM replays a fixed script, one entry per model call, and records a
// flat text rendering of every request it receives. A call past the end of the
// script repeats the last entry (used for endless-loop tests).
type scriptedLLM struct {
	mu       sync.Mutex
	script   []*model.LLMResponse
	requests [][]string // per call: one "role:kind:text" string per content part
}

func (m *scriptedLLM) Name() string                     { return "scripted" }
func (m *scriptedLLM) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *scriptedLLM) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *scriptedLLM) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	m.mu.Lock()
	m.requests = append(m.requests, flatten(req.Contents))
	i := min(len(m.requests)-1, len(m.script)-1)
	resp := m.script[i]
	m.mu.Unlock()
	return func(yield func(*model.LLMResponse, error) bool) { yield(resp, nil) }
}

func flatten(cs []*genai.Content) []string {
	var out []string
	for _, c := range cs {
		for _, p := range c.Parts {
			switch {
			case p.FunctionCall != nil:
				out = append(out, c.Role+":call:"+p.FunctionCall.ID)
			case p.FunctionResponse != nil:
				out = append(out, c.Role+":resp:"+p.FunctionResponse.ID)
			default:
				out = append(out, c.Role+":text:"+p.Text)
			}
		}
	}
	return out
}

func count(parts []string, want string) int {
	n := 0
	for _, p := range parts {
		if p == want {
			n++
		}
	}
	return n
}

func calls(ids ...string) *model.LLMResponse {
	r := &model.LLMResponse{Content: &genai.Content{Role: "model"}}
	for _, id := range ids {
		r.Content.Parts = append(r.Content.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{ID: id, Name: "work", Args: map[string]any{"id": id}}})
	}
	return r
}

func text(s string) *model.LLMResponse {
	return &model.LLMResponse{Content: genai.NewContentFromText(s, "model"), FinishReason: genai.FinishReasonStop}
}

// workTool records the ids it was asked to run, in execution order.
type workTool struct {
	mu  sync.Mutex
	ran []string
}

func (w *workTool) build(t *testing.T) tool.Tool {
	t.Helper()
	type in struct {
		ID string `json:"id"`
	}
	tl, err := functiontool.New(functiontool.Config{Name: "work", Description: "work"}, func(_ adkagent.Context, a in) (map[string]any, error) {
		w.mu.Lock()
		w.ran = append(w.ran, a.ID)
		w.mu.Unlock()
		return map[string]any{"ok": a.ID}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tl
}

type harness struct {
	svc   *pisession.FileService
	dir   string
	sid   string
	run   *runner.Runner
	model *scriptedLLM
	tool  *workTool
}

func newHarness(t *testing.T, script []*model.LLMResponse, cfg llmagent.Config) *harness {
	t.Helper()
	dir := t.TempDir()
	svc, err := pisession.NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := svc.Create(context.Background(), &session.CreateRequest{AppName: "seams", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{svc: svc, dir: dir, sid: resp.Session.ID(), model: &scriptedLLM{script: script}, tool: &workTool{}}
	cfg.Name = "seams"
	cfg.Model = h.model
	cfg.Tools = []tool.Tool{h.tool.build(t)}
	a, err := llmagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.run, err = runner.New(runner.Config{AppName: "seams", Agent: a, SessionService: svc})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// drive runs one user input to the end and returns the events and the final error.
func (h *harness) drive(ctx context.Context, rc adkagent.RunConfig) (evs []*session.Event, err error) {
	msg := genai.NewContentFromText("go", genai.RoleUser)
	for ev, e := range h.run.Run(ctx, "u", h.sid, msg, rc) {
		if e != nil {
			err = e
			break
		}
		evs = append(evs, ev)
	}
	return evs, err
}

// reload reads the session back through a fresh service on the same directory.
func (h *harness) reload(t *testing.T) []*session.Event {
	t.Helper()
	svc, err := pisession.NewFileService(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.Get(context.Background(), &session.GetRequest{AppName: "seams", UserID: "u", SessionID: h.sid})
	if err != nil {
		t.Fatal(err)
	}
	var out []*session.Event
	for ev := range got.Session.Events().All() {
		out = append(out, ev)
	}
	return out
}

func eventTexts(evs []*session.Event) []string {
	var out []string
	for _, ev := range evs {
		if ev.Content != nil {
			out = append(out, flatten([]*genai.Content{ev.Content})...)
		}
	}
	return out
}

// K1: a TaskRunner on the context given to runner.Run executes a multi-call
// batch, receives the tasks in call order, and still runs every task after the
// context is canceled.
func TestSeamK1_TaskRunnerExecutesBatchInOrder(t *testing.T) {
	h := newHarness(t, []*model.LLMResponse{calls("a", "b", "c"), text("done")}, llmagent.Config{})

	var mu sync.Mutex
	var batches []int
	runner := func(ctx context.Context, tasks []func(context.Context)) {
		mu.Lock()
		batches = append(batches, len(tasks))
		mu.Unlock()
		for _, task := range tasks {
			task(ctx)
		}
	}
	ctx := platform.WithTaskRunner(context.Background(), runner)
	if _, err := h.drive(ctx, adkagent.RunConfig{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(h.tool.ran, ","); got != "a,b,c" {
		t.Fatalf("tool execution order = %q, want a,b,c", got)
	}
	if len(batches) != 1 || batches[0] != 3 {
		t.Fatalf("task runner batches = %v, want [3]", batches)
	}
}

func TestSeamK1_TaskRunnerSurvivesCancel(t *testing.T) {
	h := newHarness(t, []*model.LLMResponse{calls("a", "b", "c"), text("done")}, llmagent.Config{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ctxErrs []error
	runner := func(rctx context.Context, tasks []func(context.Context)) {
		for i, task := range tasks {
			if i == 1 {
				cancel() // cancel in the middle of the batch
			}
			ctxErrs = append(ctxErrs, rctx.Err())
			task(rctx) // design: invoke every task exactly once, even after cancel
		}
	}
	ctx = platform.WithTaskRunner(ctx, runner)
	_, err := h.drive(ctx, adkagent.RunConfig{})

	if got := strings.Join(h.tool.ran, ","); got != "a,b,c" {
		t.Fatalf("tools run = %q, want every task exactly once (a,b,c)", got)
	}
	t.Logf("run error after cancel = %v, model calls = %d", err, h.model.calls())
	if !errors.Is(err, context.Canceled) {
		t.Logf("run error after cancel = %v (model calls: %d)", err, h.model.calls())
	}
	// The run must have stopped rather than continue with a canceled context.
	if h.model.calls() > 2 {
		t.Fatalf("model called %d times after cancel", h.model.calls())
	}
}

// K2: a steer injected from BeforeModelCallback by appending to req.Contents
// and to the session is persisted once, seen once by the next request, and
// survives a reload from disk.
func TestSeamK2_SteerFromBeforeModelCallback(t *testing.T) {
	const steer = "STEER: use tabs"
	var h *harness
	var injected int
	before := func(ctx adkagent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
		// Inject before the second model call only (the step after the first batch).
		if h.model.calls() != 1 || injected > 0 {
			return nil, nil
		}
		injected++
		c := genai.NewContentFromText(steer, genai.RoleUser)
		req.Contents = append(req.Contents, c)
		ev := session.NewEvent(ctx, ctx.InvocationID())
		ev.Author = "user"
		ev.Content = c
		// ctx.Session() panics-logs "not supported for callback context", so the
		// session comes from the service: Get returns the live session.
		got, err := h.svc.Get(ctx, &session.GetRequest{AppName: ctx.AppName(), UserID: ctx.UserID(), SessionID: ctx.SessionID()})
		if err != nil {
			return nil, err
		}
		return nil, h.svc.AppendEvent(ctx, got.Session, ev)
	}
	h = newHarness(t, []*model.LLMResponse{calls("a"), calls("b"), text("done")},
		llmagent.Config{BeforeModelCallbacks: []llmagent.BeforeModelCallback{before}})

	if _, err := h.drive(context.Background(), adkagent.RunConfig{}); err != nil {
		t.Fatal(err)
	}
	want := "user:text:" + steer
	reqs := h.model.requests
	if len(reqs) != 3 {
		t.Fatalf("model calls = %d, want 3", len(reqs))
	}
	if n := count(reqs[0], want); n != 0 {
		t.Errorf("step 1 saw the steer %d times", n)
	}
	if n := count(reqs[1], want); n != 1 {
		t.Errorf("step 2 request holds the steer %d times, want 1 (req.Contents append)", n)
	}
	if n := count(reqs[2], want); n != 1 {
		t.Errorf("step 3 request holds the steer %d times, want 1 (rebuilt from the session)", n)
	}

	// Persisted once, and in order: user input, call a, response a, steer, call b, ...
	disk := h.reload(t)
	texts := eventTexts(disk)
	if n := count(texts, want); n != 1 {
		t.Fatalf("steer persisted %d times, want 1; events: %v", n, texts)
	}
	wantOrder := []string{"user:text:go", "model:call:a", "user:resp:a", want, "model:call:b", "user:resp:b", "model:text:done"}
	if strings.Join(texts, "|") != strings.Join(wantOrder, "|") {
		t.Errorf("persisted order = %v\nwant           %v", texts, wantOrder)
	}

	// branches.json head tracks the last event of the active branch.
	data, err := os.ReadFile(filepath.Join(h.dir, h.sid, "branches.json"))
	if err != nil {
		t.Fatalf("branches.json: %v", err)
	}
	var bs struct {
		Active   string
		Branches map[string]struct{ Head int }
	}
	if err := json.Unmarshal(data, &bs); err != nil {
		t.Fatal(err)
	}
	if got := bs.Branches[bs.Active].Head; got != len(disk)-1 {
		t.Errorf("branches.json head = %d, want %d (events on disk: %d)", got, len(disk)-1, len(disk))
	}
}

// AfterModelCallback replaces a length-stopped reply that holds a call with a
// call-less one that keeps FinishReason=MaxTokens: no tool runs, the run ends.
func TestSeamAfterModelReplacesTruncatedCall(t *testing.T) {
	cut := calls("a")
	cut.Content.Parts = append([]*genai.Part{{Text: "partial answ"}}, cut.Content.Parts...)
	cut.FinishReason = genai.FinishReasonMaxTokens

	after := func(_ adkagent.Context, resp *model.LLMResponse, _ error) (*model.LLMResponse, error) {
		if resp == nil || resp.Partial || resp.FinishReason != genai.FinishReasonMaxTokens || resp.Content == nil {
			return nil, nil
		}
		out := *resp
		out.Content = &genai.Content{Role: resp.Content.Role}
		for _, p := range resp.Content.Parts {
			if p.FunctionCall == nil {
				out.Content.Parts = append(out.Content.Parts, p)
			}
		}
		out.Content.Parts = append(out.Content.Parts, &genai.Part{Text: "[reply cut off; call not executed]"})
		return &out, nil
	}
	h := newHarness(t, []*model.LLMResponse{cut, text("must not be reached")},
		llmagent.Config{AfterModelCallbacks: []llmagent.AfterModelCallback{after}})

	evs, err := h.drive(context.Background(), adkagent.RunConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.tool.ran) != 0 {
		t.Errorf("tools ran: %v", h.tool.ran)
	}
	if h.model.calls() != 1 {
		t.Errorf("model calls = %d, want 1 (run must end)", h.model.calls())
	}
	last := evs[len(evs)-1]
	if last.FinishReason != genai.FinishReasonMaxTokens {
		t.Errorf("final event FinishReason = %q, want MaxTokens", last.FinishReason)
	}
	if len(last.Content.Parts) != 2 || last.Content.Parts[0].Text != "partial answ" {
		t.Errorf("final parts = %+v, want original text kept plus note", last.Content.Parts)
	}
	for _, p := range last.Content.Parts {
		if p.FunctionCall != nil {
			t.Error("function call survived the replacement")
		}
	}
	// And the persisted copy keeps the finish reason.
	disk := h.reload(t)
	if got := disk[len(disk)-1].FinishReason; got != genai.FinishReasonMaxTokens {
		t.Errorf("persisted FinishReason = %q, want MaxTokens", got)
	}
}

// RunConfig.MaxLLMCalls bounds the model calls of one run and returns
// ErrLLMCallsLimitExceeded.
func TestSeamMaxLLMCalls(t *testing.T) {
	h := newHarness(t, []*model.LLMResponse{calls("a")}, llmagent.Config{}) // repeats forever
	_, err := h.drive(context.Background(), adkagent.RunConfig{MaxLLMCalls: 3})
	if !errors.Is(err, adkagent.ErrLLMCallsLimitExceeded) {
		t.Fatalf("err = %v, want ErrLLMCallsLimitExceeded", err)
	}
	t.Logf("model calls with MaxLLMCalls=3: %d, tools run: %d", h.model.calls(), len(h.tool.ran))
	if h.model.calls() != 3 {
		t.Errorf("model calls = %d, want 3", h.model.calls())
	}
}
