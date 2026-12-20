package tui

import (
	"os"
	"runtime"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"
)

// ttyInput is what Bubble Tea should read keys from when stdin is redirected,
// and how to release it afterwards.
type ttyInput struct {
	in      *os.File
	release func()
}

// openTTYInput opens the controlling terminal for input when stdin is not one
// (pi started with stdin piped or redirected). It returns nil when stdin is a
// terminal or no terminal can be opened; Bubble Tea then does what it would
// have done anyway.
//
// Bubble Tea opens the terminal itself in that case, and since v2.4 closes it
// when Run returns. On Windows that close waits for the console read still in
// flight, which nothing can cancel for a handle that is not stdin: the program
// then hangs on exit until a key is pressed. Owning the file here lets pi
// leave it open on Windows, where the process is exiting anyway.
func openTTYInput(stdin *os.File, goos string, open func() (*os.File, *os.File, error)) *ttyInput {
	if term.IsTerminal(stdin.Fd()) {
		return nil
	}
	in, out, err := open()
	if err != nil {
		return nil
	}
	// Bubble Tea writes to its configured output, not to this file.
	_ = out.Close()
	release := func() { _ = in.Close() }
	if goos == "windows" {
		release = func() {}
	}
	return &ttyInput{in: in, release: release}
}

// withTTYInput adds the terminal opened by [openTTYInput] to a program's
// options and returns the function that releases it once the program is done.
func withTTYInput(opts []tea.ProgramOption) ([]tea.ProgramOption, func()) {
	tty := openTTYInput(os.Stdin, runtime.GOOS, tea.OpenTTY)
	if tty == nil {
		return opts, func() {}
	}
	return append(opts, tea.WithInput(tty.in)), tty.release
}
