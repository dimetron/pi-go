package run

import "fmt"

// NoticeText renders the notice a front end shows for ev, or false when ev is
// not a notice (a session event, an input, a turn end, a steer echo or a
// boundary). Every adapter uses it, so a truncated, refused, empty, budget-
// exhausted, recovering, retrying or compacted run reads the same everywhere.
func NoticeText(ev Event) (string, bool) {
	switch ev.Kind {
	case KindRetrying, KindRecovering, KindBudgetExhausted, KindTruncated, KindEmpty, KindChecked:
		return ev.Text, ev.Text != ""
	case KindCompacted:
		return fmt.Sprintf("The context window was full; history compacted (%s). Resuming.", ev.Text), true
	case KindRefused:
		if ev.Text == "" {
			return "The model refused this request.", true
		}
		return fmt.Sprintf("The model refused this request (finish reason: %s).", ev.Text), true
	}
	return "", false
}
