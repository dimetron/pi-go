package permission

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// listApprover answers by subject and records what it was asked.
type listApprover struct {
	answers map[string]Decision
	asked   []string
}

func (l *listApprover) Approve(_ context.Context, r Request) (Decision, error) {
	l.asked = append(l.asked, r.Subject)
	return l.answers[r.Subject], nil
}

func TestEveryAgentOfABatchIsAskedAbout(t *testing.T) {
	args := `{"tasks":[{"agent":"a","task":"x"},{"agent":"b","task":"y"},{"agent":"a","task":"z"}]}`
	for _, tt := range []struct {
		b    Decision
		runs bool
	}{{AllowOnce, true}, {DenyOnce, false}} {
		ap := &listApprover{answers: map[string]Decision{"a": AllowOnce, "b": tt.b}}
		p := newPolicy(t, Options{Approver: ap, UserRules: []Rule{rule(Subagent, "", Ask)}})
		reason := p.Check(context.Background(), "subagent", decode(t, args))
		if (reason == "") != tt.runs {
			t.Errorf("b answered %v: Check = %q", tt.b, reason)
		}
		if !slices.Equal(ap.asked, []string{"a", "b"}) {
			t.Errorf("asked about %v, want each agent once", ap.asked)
		}
	}
}

func TestEveryQuestionableCommandOfALineIsAskedAbout(t *testing.T) {
	ap := &listApprover{answers: map[string]Decision{"git push": AllowOnce}}
	p := newPolicy(t, Options{Approver: ap, UserRules: []Rule{rule(Exec, "git push*", Ask), rule(Exec, "rm *", Ask)}})
	if reason := p.Check(context.Background(), "bash", map[string]any{"command": "true; git push; rm -rf x"}); reason == "" {
		t.Error("approving git push also released rm")
	}
	if !slices.Equal(ap.asked, []string{"git push", "rm -rf x"}) {
		t.Errorf("asked about %q", ap.asked)
	}
}

// When the whole line is in question, one answer about the line is enough, and
// "always" for it holds for the same line only.
func TestWholeLineIsAskedOnce(t *testing.T) {
	const line = "make && make test"
	ap := &listApprover{answers: map[string]Decision{line: AllowAlways}}
	p := newPolicy(t, Options{Approver: ap, UserRules: []Rule{rule(Exec, "", Ask)}})
	for range 2 {
		if reason := p.Check(context.Background(), "bash", map[string]any{"command": line}); reason != "" {
			t.Fatal(reason)
		}
	}
	if !slices.Equal(ap.asked, []string{line}) {
		t.Errorf("asked %q, want the line once", ap.asked)
	}
	if reason := p.Check(context.Background(), "bash", map[string]any{"command": "make install"}); reason == "" {
		t.Error("another line was covered by the saved answer")
	}
}

func TestDenyInsideAnApprovedLineHolds(t *testing.T) {
	const line = "make && rm x"
	ap := &listApprover{answers: map[string]Decision{line: AllowAlways}}
	p := newPolicy(t, Options{Approver: ap, UserRules: []Rule{rule(Exec, "", Ask), rule(Exec, "rm *", Deny)}})
	if reason := p.Check(context.Background(), "bash", map[string]any{"command": line}); reason == "" || len(ap.asked) != 0 {
		t.Errorf("Check = %q, asked %q", reason, ap.asked)
	}
}

func TestAlwaysForACallWithoutSubjectStaysNarrow(t *testing.T) {
	store := filepath.Join(t.TempDir(), "p.json")
	rules := []Rule{rule(Subagent, "", Ask)}
	ap := &listApprover{answers: map[string]Decision{"": AllowAlways}}
	list, spawn := decode(t, `{"action":"list"}`), decode(t, `{"agent":"task","task":"x"}`)

	p := newPolicy(t, Options{Approver: ap, StorePath: store, UserRules: rules})
	if reason := p.Check(context.Background(), "subagent", list); reason != "" {
		t.Fatal(reason)
	}
	for name, p := range map[string]*Policy{"same session": p, "after restart": newPolicy(t, Options{StorePath: store, UserRules: rules})} {
		if got := verdict(t, p, "subagent", list); got != Allow {
			t.Errorf("%s: list = %v, want the saved answer", name, got)
		}
		if got := verdict(t, p, "subagent", spawn); got != Ask {
			t.Errorf("%s: spawn = %v, want ask", name, got)
		}
	}
}
