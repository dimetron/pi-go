package tools

import (
	"errors"
	"strings"
	"testing"
)

func TestCapRunesCollapsesWhitespaceAndCutsAtRuneBoundary(t *testing.T) {
	if got := capRunes("  one\n two\t three  ", 40); got != "one two three" {
		t.Errorf("got %q", got)
	}
	got := capRunes(strings.Repeat("é", 20), 9)
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("got %q, want an ellipsis", got)
	}
	body := strings.TrimSuffix(got, "...")
	if len(body) > 9 || !strings.HasPrefix(strings.Repeat("é", 20), body) {
		t.Errorf("cut %q is not a clean prefix of at most 9 bytes", body)
	}
}

func TestBackgroundActionsNeedARegistry(t *testing.T) {
	if _, err := backgroundList(nil, ""); !errors.Is(err, ErrNoBackgroundSink) {
		t.Errorf("list: %v", err)
	}
	if _, err := backgroundStop(nil, "", "bg-1"); !errors.Is(err, ErrNoBackgroundSink) {
		t.Errorf("stop: %v", err)
	}
	if _, err := backgroundSpawn(nil, nil, SubagentInput{}, nil, nil); !errors.Is(err, ErrNoBackgroundSink) {
		t.Errorf("spawn: %v", err)
	}
}

func TestBackgroundStopArguments(t *testing.T) {
	reg := NewBackgroundRegistry()
	t.Cleanup(reg.Shutdown)
	if _, err := backgroundStop(reg, "", "   "); err == nil || !strings.Contains(err.Error(), "needs a handle") {
		t.Errorf("empty handle: %v", err)
	}
	if _, err := backgroundStop(reg, "", "bg-404"); err == nil || !strings.Contains(err.Error(), "no background run") {
		t.Errorf("unknown handle: %v", err)
	}
	out, err := backgroundStop(reg, "", " all ")
	if err != nil || out.Mode != "stop" || !strings.Contains(out.Summary, "stopped 0") {
		t.Errorf("stop all on an empty registry: %+v, %v", out, err)
	}
	list, err := backgroundList(reg, "")
	if err != nil || list.Mode != "list" || !strings.Contains(list.Summary, "0 background run(s), 0 running") {
		t.Errorf("list: %+v, %v", list, err)
	}
}
