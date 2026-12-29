package run

import "context"

// StopWhenDone ends the session once ctx is canceled, for a front end that
// runs one prompt and leaves: the running input is canceled, queued ones are
// dropped, then the session shuts down so subscribers' streams close after the
// events already emitted. Waiting for idle in between matters: an input
// dropped before it started emits no TurnEnd, so closing the stream is the only
// way its consumer learns that nothing more will come.
//
// The returned function stops the watch, as context.AfterFunc's does.
func (s *Session) StopWhenDone(ctx context.Context) (cancel func() bool) {
	return context.AfterFunc(ctx, func() {
		s.Stop(StopUser)
		<-s.Idle()
		s.Stop(StopShutdown)
	})
}
