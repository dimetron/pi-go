package permission

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// decode makes arguments the way the model's tool call does: through JSON, so
// lists are []any.
func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// A deny rule on one agent must hold when that agent is named inside a
// parallel or chain call.
func TestSubagentRulesSeeEveryAgentOfABatch(t *testing.T) {
	deny := Rule{EffectClass: Subagent, Match: "task", Action: Deny}
	ask := Rule{EffectClass: Subagent, Match: "reviewer", Action: Ask}
	cases := []struct {
		name string
		args string
		want Action
	}{
		{"single denied", `{"agent":"task","task":"x"}`, Deny},
		{"single other", `{"agent":"explore","task":"x"}`, Allow},
		{"parallel hides denied", `{"tasks":[{"agent":"explore","task":"x"},{"agent":"task","task":"y"}]}`, Deny},
		{"chain hides denied", `{"chain":[{"agent":"explore","task":"x"},{"agent":"task","task":"{previous}"}]}`, Deny},
		{"parallel clean", `{"tasks":[{"agent":"explore","task":"x"},{"agent":"plan","task":"y"}]}`, Allow},
		{"worst wins: deny over ask", `{"tasks":[{"agent":"reviewer","task":"x"},{"agent":"task","task":"y"}]}`, Deny},
		{"ask in a batch", `{"tasks":[{"agent":"explore","task":"x"},{"agent":"reviewer","task":"y"}]}`, Ask},
		{"list has no agent", `{"action":"list"}`, Allow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newPolicy(t, Options{UserRules: []Rule{deny, ask}})
			if got := verdict(t, p, "subagent", decode(t, c.args)); got != c.want {
				t.Errorf("verdict = %v, want %v", got, c.want)
			}
			// And through the callback the agent actually runs.
			reason := p.Check(context.Background(), "subagent", decode(t, c.args))
			if (c.want == Deny) != strings.Contains(reason, "blocked by") {
				t.Errorf("Check = %q for a %v verdict", reason, c.want)
			}
		})
	}
}

func TestSubagentMalformedBatchDenies(t *testing.T) {
	p := newPolicy(t, Options{})
	for _, args := range []string{`{"tasks":"task"}`, `{"tasks":[1]}`, `{"chain":[{"agent":3}]}`} {
		if reason := p.Check(context.Background(), "subagent", decode(t, args)); !strings.Contains(reason, "permission denied") {
			t.Errorf("%s: malformed batch was allowed (%q)", args, reason)
		}
	}
}

// Messages show the path as the user knows it, not the case-folded form used
// for matching.
func TestMessagesShowOriginalCase(t *testing.T) {
	fold := true
	cwd := t.TempDir()
	p := newPolicy(t, Options{Cwd: cwd, FoldCase: &fold, UserRules: []Rule{rule(FSWrite, "**/Secret.env", Deny)}})
	reason := p.Check(context.Background(), "write", map[string]any{"file_path": "Sub/Secret.env"})
	if !strings.Contains(reason, "Sub/Secret.env") {
		t.Errorf("message lost the original case: %q", reason)
	}
}
