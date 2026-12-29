package run

import (
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// Kind says what an Event carries.
type Kind int

const (
	// KindEvent carries one ADK session event (Event.Session): model text,
	// thinking, a tool call or a tool result, partial or final.
	KindEvent Kind = iota
	// KindInput marks the start of one user input (Text, Synthetic).
	KindInput
	// KindRetrying announces a retry of a run that produced nothing (Text).
	KindRetrying
	// KindRecovering announces a recovery prompt after the loop detector
	// fired (Text is the detector's reason).
	KindRecovering
	// KindSteered reports that a steer message reached the model (Text).
	KindSteered
	// KindCompacted reports that the history was compacted after a context
	// overflow (Text is the summary line).
	KindCompacted
	// KindBudgetExhausted reports that the step allowance ran out.
	KindBudgetExhausted
	// KindTruncated reports a reply cut off at the output limit. Calls in it
	// were not executed.
	KindTruncated
	// KindRefused reports a reply the model refused to give (Text is the
	// finish reason).
	KindRefused
	// KindEmpty reports a turn that ended without any reply.
	KindEmpty
	// KindBoundary marks the end of one ADK run that is not the end of the
	// input: a recovery, continue or resume run follows. Text says why.
	KindBoundary
	// KindChecked reports what an end check found (Text).
	KindChecked
	// KindTurnEnd ends one user input. Outcome, Err, Usage and Elapsed are set.
	KindTurnEnd
)

// Outcome says how one user input ended.
type Outcome int

const (
	// OutcomeDone is a normal final answer.
	OutcomeDone Outcome = iota
	// OutcomeBudget means the step allowance ran out; the model was asked to
	// report and its calls were dropped.
	OutcomeBudget
	// OutcomeTruncated means the reply was cut off twice.
	OutcomeTruncated
	// OutcomeRefused means the model refused.
	OutcomeRefused
	// OutcomeEmpty means the model produced nothing.
	OutcomeEmpty
	// OutcomeLoop means the loop detector fired more often than the
	// recovery budget allows.
	OutcomeLoop
	// OutcomeError means the run failed (Event.Err).
	OutcomeError
	// OutcomeStopped means Stop ended the input.
	OutcomeStopped
)

func (o Outcome) String() string {
	switch o {
	case OutcomeDone:
		return "done"
	case OutcomeBudget:
		return "budget"
	case OutcomeTruncated:
		return "truncated"
	case OutcomeRefused:
		return "refused"
	case OutcomeEmpty:
		return "empty"
	case OutcomeLoop:
		return "loop"
	case OutcomeError:
		return "error"
	case OutcomeStopped:
		return "stopped"
	default:
		return "unknown"
	}
}

// Event is what a subscriber receives: a session event, or a notice about
// what the run session did around it.
type Event struct {
	Kind Kind
	// Session is set for KindEvent only.
	Session *session.Event
	// Text is the notice text, or the input text for KindInput.
	Text string
	// Synthetic marks an input the session generated (a recovery, continue or
	// resume prompt) rather than one a user or follow-up queue supplied.
	Synthetic bool
	// Outcome, Err, Usage and Elapsed are set on KindTurnEnd.
	Outcome Outcome
	Err     error
	Usage   *genai.GenerateContentResponseUsageMetadata
	Elapsed time.Duration
}

// Delivery says when a submitted input reaches the model.
type Delivery int

const (
	// Steer reaches the model at the next step of the running input, without
	// canceling running tools. With nothing running it starts an input.
	Steer Delivery = iota
	// FollowUp runs when the current input would end. With nothing running it
	// starts an input.
	FollowUp
)

// Input is one message for the session.
type Input struct {
	Text string
	// Synthetic marks input that did not come from the user (a background
	// subagent's result, say). Adapters should not echo it as user text.
	Synthetic bool
}

// StopReason says why Stop was called.
type StopReason int

const (
	// StopUser cancels the running input and drops queued ones; the session
	// stays usable.
	StopUser StopReason = iota
	// StopShutdown does the same and ends the session: Submit then fails with
	// ErrClosed and subscribers' channels close.
	StopShutdown
)

func addUsage(dst, src *genai.GenerateContentResponseUsageMetadata) *genai.GenerateContentResponseUsageMetadata {
	if src == nil {
		return dst
	}
	if dst == nil {
		c := *src
		return &c
	}
	dst.PromptTokenCount += src.PromptTokenCount
	dst.CandidatesTokenCount += src.CandidatesTokenCount
	dst.TotalTokenCount += src.TotalTokenCount
	dst.CachedContentTokenCount += src.CachedContentTokenCount
	dst.ThoughtsTokenCount += src.ThoughtsTokenCount
	return dst
}
