package run

import (
	"testing"

	"google.golang.org/genai"
)

func TestOutcomeString(t *testing.T) {
	want := map[Outcome]string{
		OutcomeDone:      "done",
		OutcomeBudget:    "budget",
		OutcomeTruncated: "truncated",
		OutcomeRefused:   "refused",
		OutcomeEmpty:     "empty",
		OutcomeLoop:      "loop",
		OutcomeError:     "error",
		OutcomeStopped:   "stopped",
		Outcome(-1):      "unknown",
	}
	for outcome, name := range want {
		if got := outcome.String(); got != name {
			t.Errorf("Outcome(%d).String() = %q, want %q", int(outcome), got, name)
		}
	}
}

func TestAddUsage(t *testing.T) {
	first := &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount: 1, CandidatesTokenCount: 2, TotalTokenCount: 3,
		CachedContentTokenCount: 4, ThoughtsTokenCount: 5,
	}
	if got := addUsage(nil, nil); got != nil {
		t.Fatalf("addUsage(nil, nil) = %+v, want nil", got)
	}
	sum := addUsage(nil, first)
	sum = addUsage(sum, nil)
	sum = addUsage(sum, first)
	if sum.PromptTokenCount != 2 || sum.CandidatesTokenCount != 4 || sum.TotalTokenCount != 6 ||
		sum.CachedContentTokenCount != 8 || sum.ThoughtsTokenCount != 10 {
		t.Errorf("sum = %+v, want every count doubled", sum)
	}
	if first.PromptTokenCount != 1 {
		t.Error("addUsage changed its source")
	}
}
