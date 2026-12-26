package agent

import (
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/provider"
)

func TestRejectMalformedToolArgs(t *testing.T) {
	res, err := rejectMalformedToolArgs(nil, nil, map[string]any{provider.MalformedToolArgsKey: "arguments were not valid JSON; truncated"})
	if err != nil || res == nil || !strings.Contains(res["error"].(string), "truncated") {
		t.Fatalf("res=%v err=%v, want the error returned as the tool result", res, err)
	}
	if res, _ := rejectMalformedToolArgs(nil, nil, map[string]any{"path": "a"}); res != nil {
		t.Errorf("well-formed args short-circuited: %v", res)
	}
	if res, _ := rejectMalformedToolArgs(nil, nil, nil); res != nil {
		t.Errorf("nil args short-circuited: %v", res)
	}
}

func TestBuildRunnerPrependsMalformedArgsGuard(t *testing.T) {
	cbs := withMalformedArgsGuard(nil)
	if len(cbs) != 1 {
		t.Fatalf("len = %d, want 1", len(cbs))
	}
}
