package run

import "testing"

// A turn's end is emitted before the session goes idle, and a whole turn can be
// over before its events are read. MoreAfter must be right in both windows.
func TestMoreAfter(t *testing.T) {
	for _, tt := range []struct {
		name string
		s    *Session
		seen int
		want bool
	}{
		{"end read, session not idle yet", &Session{begun: 1, running: true, working: true}, 1, false},
		{"idle, a follow-up's events unread", &Session{begun: 2}, 1, true},
		{"follow-up queued", &Session{begun: 1, working: true, follow: []Input{{Text: "x"}}}, 1, true},
		{"steer that missed the turn", &Session{begun: 1, running: true, steers: []Input{{Text: "x"}}}, 1, true},
		{"all read", &Session{begun: 2}, 2, false},
	} {
		if got := tt.s.MoreAfter(tt.seen); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}
