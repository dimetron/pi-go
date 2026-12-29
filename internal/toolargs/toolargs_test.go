package toolargs

import "testing"

func TestError(t *testing.T) {
	if msg, ok := Error(map[string]any{MalformedKey: "cut off"}); !ok || msg != "cut off" {
		t.Errorf("Error = %q, %v", msg, ok)
	}
	for _, args := range []map[string]any{nil, {"path": "a"}, {MalformedKey: ""}, {MalformedKey: 1}} {
		if _, ok := Error(args); ok {
			t.Errorf("Error(%v) reported a marker", args)
		}
	}
}
