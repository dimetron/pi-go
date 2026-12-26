package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/appinit"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/tools"
)

// errEmptyReply is returned by the one-shot modes when the model ended its turn
// without any reply. It keeps their exit status non-zero, as it was when the
// agent package retried an empty turn itself and then gave up.
var errEmptyReply = errors.New("the model returned an empty response (no text and no tool calls)")

// oneShot is a run session driven for a single prompt: the front end ranges
// over Events until the turn ends and calls Close when it is done.
type oneShot struct {
	Events <-chan run.Event
	sess   *run.Session
	detach func()
	unhook func() bool
	// bg and wait: background subagents the turn started (see more).
	bg   *tools.BackgroundRegistry
	wait time.Duration
}

// startOneShot runs prompt on a run session for ag. The session is subscribed
// before the prompt is submitted, so no event is missed. Canceling ctx stops the
// turn, which then ends with run.OutcomeStopped.
func startOneShot(ctx context.Context, rd *appinit.RunDeps, ag *agent.Agent, sessionID, prompt string) (*oneShot, error) {
	sess, err := rd.NewSession(ag, sessionID)
	if err != nil {
		return nil, err
	}
	ch, detach := sess.Subscribe()
	o := &oneShot{Events: ch, sess: sess, detach: detach}
	if rd != nil {
		o.bg, o.wait = rd.Background, rd.BackgroundWaitTimeout()
		if o.bg != nil {
			// Without a sink the subagent tool refuses background runs, since
			// their result would have nowhere to go.
			o.bg.SetSink(run.BackgroundSink(sess))
		}
	}
	if err := sess.Submit(run.Input{Text: prompt}, run.FollowUp); err != nil {
		o.unhook = func() bool { return false }
		o.Close()
		return nil, err
	}
	o.unhook = sess.StopWhenDone(ctx)
	return o, nil
}

// more is called when a turn ended. It reports whether another turn follows:
// background subagents the turn started are waited for (at most --background-timeout, then
// they are stopped and note says so), and each delivered result runs as a
// follow-up turn on the same session.
func (o *oneShot) more(ctx context.Context) (follows bool, note string) {
	if o.bg == nil {
		return false, ""
	}
	if o.bg.Running() > 0 {
		wctx, cancel := context.WithTimeout(ctx, o.wait)
		err := o.bg.WaitBackground(wctx)
		cancel()
		if err != nil {
			n := o.bg.StopAll()
			if ctx.Err() == nil {
				note = fmt.Sprintf("pi-go: stopped %d background subagent(s) still running after %s (--background-timeout)", n, o.wait)
			}
		}
	}
	if ctx.Err() != nil {
		return false, note
	}
	select {
	case <-o.sess.Idle():
		return false, note
	default:
		return true, note
	}
}

// Close detaches from the session and ends it.
func (o *oneShot) Close() {
	o.unhook()
	o.detach()
	o.sess.Shutdown(run.ShutdownWait)
}

// turnError is the error a one-shot mode returns for a turn that did not end
// well, or nil. A budget, truncation or refusal is reported as a notice and is
// not a failure of the run.
func turnError(ev run.Event) error {
	switch ev.Outcome {
	case run.OutcomeError, run.OutcomeLoop:
		return ev.Err
	case run.OutcomeEmpty:
		return errEmptyReply
	}
	return nil
}
