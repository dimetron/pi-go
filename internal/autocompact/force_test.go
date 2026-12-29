package autocompact

import (
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/agent"
	pisession "github.com/dimetron/pi-go/internal/session"
	"github.com/dimetron/pi-go/internal/tools"

	adksession "google.golang.org/adk/v2/session"
)

func TestForceCompactNeedsASessionService(t *testing.T) {
	t.Parallel()
	if ForceCompact(Deps{}) != nil {
		t.Fatal("ForceCompact without a session service must return nil so callers can install it unconditionally")
	}
}

func TestForceCompactRejectsBadSessions(t *testing.T) {
	t.Parallel()
	svc, err := pisession.NewFileService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	force := ForceCompact(Deps{SessionSvc: svc})
	if _, err := force(t.Context(), ""); err == nil {
		t.Error("an empty session id was accepted")
	}
	if _, err := force(t.Context(), "does-not-exist"); err == nil {
		t.Error("compacting a session that does not exist succeeded")
	}
}

// The meter said nothing was wrong, the provider said otherwise: ForceCompact
// summarizes regardless, even with the config switched off and the meter at 0.
func TestForceCompactSummarizesWhateverTheMeterSays(t *testing.T) {
	t.Parallel()
	for name, llm := range map[string]*stubLLM{"placeholder summarizer": nil, "llm summarizer": {text: "handoff from stub"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc, err := pisession.NewFileService(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id := seedCompactableSession(t, svc)
			meter := NewMeter()
			meter.SetContextWindowSize(200_000)
			cfg := pisession.DefaultAutoCompactConfig()
			cfg.Enabled = false
			cfg.KeepRecentEvents = 2

			var notices []string
			deps := Deps{SessionSvc: svc, Tracker: meter, Deduper: tools.NewResultDeduper(), Cfg: cfg,
				Notify: func(m string) { notices = append(notices, m) }}
			if llm != nil {
				deps.SummarizerLLM = llm
			}
			msg, err := ForceCompact(deps)(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(msg, "Summarized") {
				t.Errorf("message = %q, want a Summarized outcome", msg)
			}
			if len(notices) != 1 || notices[0] != msg {
				t.Errorf("notices = %q, want the outcome line reported once", notices)
			}
			if meter.BodyTokens() <= 0 {
				t.Error("the rebuilt window's size was not pushed to the meter")
			}
			if llm != nil {
				get, err := svc.Get(t.Context(), &adksession.GetRequest{AppName: agent.AppName, UserID: agent.DefaultUserID, SessionID: id})
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for ev := range get.Session.Events().All() {
					if ev.Content == nil {
						continue
					}
					for _, p := range ev.Content.Parts {
						found = found || strings.Contains(p.Text, "handoff from stub")
					}
				}
				if !found {
					t.Error("the LLM's summary is not in the rebuilt session")
				}
			}
		})
	}
}
