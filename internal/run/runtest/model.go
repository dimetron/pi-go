// Package runtest is a scripted fake model and a minimal agent for testing code
// that drives internal/run: the run session itself and, later, each front-end
// adapter. The same script then runs through every adapter.
package runtest

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// ErrOverflow is a provider error for a request that did not fit the context
// window. Its text matches run.IsContextOverflow's phrases.
var ErrOverflow = errors.New("prompt is too long: 250000 tokens > 200000 maximum context length")

// ErrTransient is a provider error internal/retry treats as retryable.
var ErrTransient = errors.New("HTTP 503 service unavailable")

// Step is one scripted model call.
type Step struct {
	// Resp is the final response. Ignored when Err or Fn is set.
	Resp *model.LLMResponse
	// Err fails the call before any response.
	Err error
	// Fn computes the step from the request. Use it for faults that depend on
	// the request, such as "overflow while the history is long".
	Fn func(req *model.LLMRequest) Step
	// Delay waits before answering; the context ends it early.
	Delay time.Duration
}

// Model replays a script, one Step per call. A call past the end repeats the
// last step, which makes an endless loop one line.
type Model struct {
	mu       sync.Mutex
	steps    []Step
	requests [][]string
	tools    []int
}

// NewModel returns a Model that replays steps.
func NewModel(steps ...Step) *Model { return &Model{steps: steps} }

// Name implements model.LLM.
func (m *Model) Name() string { return "runtest" }

// Capabilities implements model.LLM.
func (m *Model) Capabilities() model.Capabilities { return model.Capabilities{} }

// Calls is the number of model calls so far.
func (m *Model) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

// Requests returns, per call, one "role:kind:text" string per content part:
// kind is text, call (text is the call id) or resp (the response id).
func (m *Model) Requests() [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([][]string(nil), m.requests...)
}

// ToolDecls returns, per call, how many tool declarations the request carried.
func (m *Model) ToolDecls() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.tools...)
}

// GenerateContent implements model.LLM. In streaming mode a text reply is sent
// as a partial chunk first, then as the final response, as SSE providers do.
func (m *Model) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	m.mu.Lock()
	m.requests = append(m.requests, Flatten(req.Contents))
	decls := 0
	if req.Config != nil {
		for _, t := range req.Config.Tools {
			decls += len(t.FunctionDeclarations)
		}
	}
	m.tools = append(m.tools, decls)
	var step Step
	if len(m.steps) > 0 {
		step = m.steps[min(len(m.requests)-1, len(m.steps)-1)]
	}
	m.mu.Unlock()
	if step.Fn != nil {
		step = step.Fn(req)
	}

	return func(yield func(*model.LLMResponse, error) bool) {
		if step.Delay > 0 {
			select {
			case <-time.After(step.Delay):
			case <-ctx.Done():
				yield(nil, ctx.Err())
				return
			}
		}
		if step.Err != nil {
			yield(nil, step.Err)
			return
		}
		resp := step.Resp
		if resp == nil {
			resp = &model.LLMResponse{}
		}
		if stream && resp.Content != nil {
			if txt := textOf(resp.Content); txt != "" {
				partial := &model.LLMResponse{Partial: true, Content: genai.NewContentFromText(txt, genai.RoleModel)}
				if !yield(partial, nil) {
					return
				}
			}
		}
		yield(resp, nil)
	}
}

func textOf(c *genai.Content) string {
	s := ""
	for _, p := range c.Parts {
		if p.FunctionCall == nil && !p.Thought {
			s += p.Text
		}
	}
	return s
}

// Flatten renders contents as "role:kind:text" strings, one per part.
func Flatten(cs []*genai.Content) []string {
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

// Count returns how often want occurs in parts.
func Count(parts []string, want string) int {
	n := 0
	for _, p := range parts {
		if p == want {
			n++
		}
	}
	return n
}

// Reply is a final text answer.
func Reply(s string) Step {
	return Step{Resp: &model.LLMResponse{Content: genai.NewContentFromText(s, genai.RoleModel), FinishReason: genai.FinishReasonStop}}
}

// Call is a reply that calls tool name once per id, with {"id": id} arguments.
func Call(name string, ids ...string) Step {
	r := &model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel}}
	for _, id := range ids {
		r.Content.Parts = append(r.Content.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{
			ID: id, Name: name, Args: map[string]any{"id": id},
		}})
	}
	return Step{Resp: r}
}

// CallNamed is a reply holding one call per (name, id) pair, in order.
func CallNamed(pairs ...[2]string) Step {
	r := &model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel}}
	for _, p := range pairs {
		r.Content.Parts = append(r.Content.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{
			ID: p[1], Name: p[0], Args: map[string]any{"id": p[1]},
		}})
	}
	return Step{Resp: r}
}

// Cut is a reply stopped at the output limit: text, and optionally a call whose
// arguments were cut off.
func Cut(text, tool, id string) Step {
	r := &model.LLMResponse{FinishReason: genai.FinishReasonMaxTokens, Content: &genai.Content{Role: genai.RoleModel}}
	if text != "" {
		r.Content.Parts = append(r.Content.Parts, &genai.Part{Text: text})
	}
	if tool != "" {
		r.Content.Parts = append(r.Content.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{ID: id, Name: tool, Args: map[string]any{"id": id}}})
	}
	return Step{Resp: r}
}

// Refusal is a reply the provider stopped for safety, with no content.
func Refusal() Step {
	return Step{Resp: &model.LLMResponse{FinishReason: genai.FinishReasonSafety, Content: &genai.Content{Role: genai.RoleModel}}}
}

// Empty is a reply with no text and no calls.
func Empty() Step {
	return Step{Resp: &model.LLMResponse{FinishReason: genai.FinishReasonStop, Content: &genai.Content{Role: genai.RoleModel}}}
}

// Fail is a call that errors.
func Fail(err error) Step { return Step{Err: err} }

// After delays a step.
func After(d time.Duration, s Step) Step { s.Delay = d; return s }

// Repeat returns n copies of s.
func Repeat(n int, s Step) []Step {
	out := make([]Step, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// Script joins steps and slices of steps into one script.
func Script(parts ...any) []Step {
	var out []Step
	for _, p := range parts {
		switch v := p.(type) {
		case Step:
			out = append(out, v)
		case []Step:
			out = append(out, v...)
		default:
			panic(fmt.Sprintf("runtest.Script: unsupported %T", p))
		}
	}
	return out
}

// TextAndCall is a reply with text followed by one call to tool.
func TextAndCall(text, tool, id string) Step {
	s := Call(tool, id)
	s.Resp.Content.Parts = append([]*genai.Part{{Text: text}}, s.Resp.Content.Parts...)
	return s
}
