package cli

import (
	"testing"

	"github.com/dimetron/pi-go/internal/tools"
)

func TestSocketSinkRefusesOtherSessions(t *testing.T) {
	var got []string
	sink := socketSink("B", tools.BackgroundSinkFunc(func(r tools.BackgroundResult) error {
		got = append(got, r.Handle)
		return nil
	}))
	if err := sink.DeliverBackground(tools.BackgroundResult{Handle: "bg-1", SessionID: "A"}); err == nil {
		t.Error("a result of session A was accepted for B")
	}
	if err := sink.DeliverBackground(tools.BackgroundResult{Handle: "bg-2", SessionID: "B"}); err != nil {
		t.Error(err)
	}
	if len(got) != 1 || got[0] != "bg-2" {
		t.Errorf("delivered %v", got)
	}
}
