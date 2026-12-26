package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// shutdownSignals are the signals that end a run in a headless mode: Ctrl-C,
// a parent's stop (SIGTERM, which is how a parent pi stops a subagent) and the
// terminal going away (SIGHUP). All three must cancel the run's context so the
// deferred cleanup runs: it kills the bash supervisor's process groups and the
// background subagents. A process that dies by an unhandled SIGTERM runs none
// of that, and what it started is re-parented to PID 1.
//
// syscall.SIGTERM and syscall.SIGHUP exist on Windows too; there they are
// never delivered, and Ctrl-C and console close are what arrive.
func shutdownSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}

// notifyShutdown returns a context canceled by any of shutdownSignals.
func notifyShutdown(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, shutdownSignals()...)
}

// notifyTerminate is notifyShutdown without Ctrl-C, for the TUI: there Ctrl-C
// is a key that the program handles itself.
func notifyTerminate(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGHUP)
}
