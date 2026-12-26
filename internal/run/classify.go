package run

import (
	"errors"
	"strings"

	"google.golang.org/genai"
)

// ErrContextOverflow is what a provider should wrap when the request did not
// fit the model's context window. IsContextOverflow also recognizes the
// common provider phrasings, so a provider that has not adopted it yet still
// triggers compaction.
var ErrContextOverflow = errors.New("context window exceeded")

var overflowPhrases = []string{
	"context_length_exceeded",
	"context length",
	"context window",
	"maximum context",
	"prompt is too long",
	"input is too long",
	"too many tokens",
	"exceeds the maximum number of tokens",
	"reduce the length of the messages",
	"input token count",
}

// IsContextOverflow reports whether err says the request was too large for the
// model's context window.
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrContextOverflow) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, p := range overflowPhrases {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

// isRefusal reports whether a finish reason means the model declined to answer.
func isRefusal(fr genai.FinishReason) bool {
	switch fr {
	case genai.FinishReasonSafety, genai.FinishReasonBlocklist,
		genai.FinishReasonProhibitedContent, genai.FinishReasonSPII,
		genai.FinishReasonImageSafety, genai.FinishReasonImageProhibitedContent,
		genai.FinishReasonRecitation, genai.FinishReasonModelArmor:
		return true
	}
	return false
}
