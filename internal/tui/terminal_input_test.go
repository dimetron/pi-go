package tui

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// redirectedStdin returns a regular file standing in for a stdin that is not
// a terminal.
func redirectedStdin(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// fakeTTY returns an opener handing out two regular files as the terminal's
// input and output.
func fakeTTY(t *testing.T) (open func() (*os.File, *os.File, error), in, out *os.File) {
	t.Helper()
	dir := t.TempDir()
	in, err := os.Create(filepath.Join(dir, "in"))
	if err != nil {
		t.Fatal(err)
	}
	out, err = os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = out.Close() })
	return func() (*os.File, *os.File, error) { return in, out, nil }, in, out
}

// closed reports whether f has been closed. It asks with Seek because Stat on
// Windows answers for a closed file too.
func closed(f *os.File) bool {
	_, err := f.Seek(0, io.SeekCurrent)
	return errors.Is(err, os.ErrClosed)
}

// TestOpenTTYInput_LeftOpenOnWindows guards the exit hang: on Windows closing
// the console input waits for a read that cannot be canceled, so release must
// not close it there.
func TestOpenTTYInput_LeftOpenOnWindows(t *testing.T) {
	for goos, wantClosed := range map[string]bool{"windows": false, "linux": true, "darwin": true} {
		open, in, out := fakeTTY(t)
		tty := openTTYInput(redirectedStdin(t), goos, open)
		if tty == nil || tty.in != in {
			t.Fatalf("%s: got %+v, want the opened terminal input", goos, tty)
		}
		if !closed(out) {
			t.Errorf("%s: the unused terminal output was left open", goos)
		}
		if closed(in) {
			t.Fatalf("%s: input closed before the program ran", goos)
		}
		tty.release()
		if closed(in) != wantClosed {
			t.Errorf("%s: input closed after release = %v, want %v", goos, closed(in), wantClosed)
		}
	}
}

func TestOpenTTYInput_NoTerminalToOpen(t *testing.T) {
	open := func() (*os.File, *os.File, error) { return nil, nil, errors.New("no tty") }
	if tty := openTTYInput(redirectedStdin(t), "linux", open); tty != nil {
		t.Errorf("got %+v, want nil so Bubble Tea reports the missing terminal itself", tty)
	}
}
