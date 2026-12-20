package guardrail

import (
	"context"
	"iter"

	"google.golang.org/adk/v2/model"
)

// WrapModel wraps an LLM model to track token usage via the guardrail tracker.
// Each response's UsageMetadata is recorded. If the daily limit is exceeded,
// subsequent calls return an error.
func WrapModel(llm model.LLM, tracker *Tracker) model.LLM {
	if tracker == nil {
		return llm
	}
	return &guardedModel{inner: llm, tracker: tracker}
}

type guardedModel struct {
	inner   model.LLM
	tracker *Tracker
}

func (g *guardedModel) Name() string {
	return g.inner.Name()
}

// Capabilities forwards the wrapped model's answer: the guardrail wrapper only
// meters token usage and never changes what the request or the model accepts.
func (g *guardedModel) Capabilities() model.Capabilities {
	return g.inner.Capabilities()
}

func (g *guardedModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	// Pre-check: fail fast if limit already exceeded.
	if err := g.tracker.Check(); err != nil {
		return func(yield func(*model.LLMResponse, error) bool) {
			yield(&model.LLMResponse{
				ErrorCode:    "DAILY_LIMIT_EXCEEDED",
				ErrorMessage: err.Error(),
			}, nil)
		}
	}

	inner := g.inner.GenerateContent(ctx, req, stream)

	return func(yield func(*model.LLMResponse, error) bool) {
		for resp, err := range inner {
			// Track usage from each response chunk.
			if resp != nil && resp.UsageMetadata != nil {
				u := resp.UsageMetadata
				// PromptTokenCount is inclusive of cache reads; pass the cached
				// portion through so cost reporting can discount it.
				_ = g.tracker.AddWithCache(u.PromptTokenCount, u.CandidatesTokenCount, u.CachedContentTokenCount)
			}
			if !yield(resp, err) {
				return
			}
		}
	}
}
