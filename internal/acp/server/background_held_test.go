package server

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/appinit"
	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/run"
	"github.com/dimetron/pi-go/internal/run/runtest"
	pisession "github.com/dimetron/pi-go/internal/session"
	"github.com/dimetron/pi-go/internal/subagent"
	"github.com/dimetron/pi-go/internal/tools"
)

// A prompt is request-scoped, so a background subagent that finishes after its
// turn has no session to push into: the registry holds the result and
// runPromptTurn puts it in front of the next prompt, once.
func TestPromptPrependsHeldBackgroundResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake child is a bash script")
	}
	bin := filepath.Join(t.TempDir(), "fake-pi")
	child := "#!/bin/bash\nprintf '{\"type\":\"text_delta\",\"delta\":\"CHILD-FOUND-IT\"}\\n'\n"
	if err := os.WriteFile(bin, []byte(child), 0o755); err != nil {
		t.Fatal(err)
	}
	agents, err := subagent.LoadBundledAgents()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	orch := subagent.NewOrchestrator(&cfg, "", agents)
	orch.SetPiBinary(bin)
	t.Cleanup(orch.Shutdown)

	reg := tools.NewBackgroundRegistry()
	reg.HoldResults() // what initPiSessionState does for a prompt-scoped session
	t.Cleanup(reg.Shutdown)
	subTool, err := tools.NewSubagentTool(orch, nil, tools.WithBackground(reg))
	if err != nil {
		t.Fatal(err)
	}

	bgCall := runtest.Step{Resp: &model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{
		FunctionCall: &genai.FunctionCall{ID: "c1", Name: "subagent", Args: map[string]any{
			"agent": "explore", "task": "dig", "background": true}},
	}}}}}
	mdl := runtest.NewModel(bgCall, runtest.Reply("started it"), runtest.Reply("second"), runtest.Reply("third"))

	svc, err := pisession.NewFileService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var cb appinit.Callbacks
	deps := appinit.WireRun(&cb, svc, 0)
	ag, err := agent.New(agent.Config{
		Model: mdl, Tools: []tool.Tool{subTool}, Instruction: "test",
		SessionService:       svc,
		BeforeModelCallbacks: cb.BeforeModel,
		AfterModelCallbacks:  cb.AfterModel,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := ag.CreateSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := deps.NewSession(ag, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Stop(run.StopShutdown) })
	ps := &piSessionState{
		agent: ag, sess: sess, sessionID: id, streamProxy: &streamProxy{},
		bashSup: tools.NewBashSupervisor(), background: reg,
	}
	h := promptHandler(func(context.Context, PromptTurn) (*piSessionState, error) { return ps, nil })

	prompt := func(text string) {
		t.Helper()
		if _, err := h(context.Background(), PromptTurn{SessionID: "s", Prompt: text, Updater: &textUpdater{}}); err != nil {
			t.Fatalf("prompt %q: %v", text, err)
		}
	}
	prompt("start it")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := reg.WaitBackground(ctx); err != nil {
		t.Fatal(err)
	}
	prompt("what now")
	prompt("and again")

	// last returns the last user text part of request i.
	reqs := mdl.Requests()
	if len(reqs) != 4 {
		t.Fatalf("model calls = %d, want 4: %q", len(reqs), reqs)
	}
	last := func(i int) string {
		var u string
		for _, p := range reqs[i] {
			if strings.HasPrefix(p, "user:text:") {
				u = p
			}
		}
		return u
	}
	second := last(2)
	for _, want := range []string{"CHILD-FOUND-IT", "<subagent_output>", "what now"} {
		if !strings.Contains(second, want) {
			t.Errorf("the prompt after the run lacks %q:\n%s", want, second)
		}
	}
	if strings.Index(second, "CHILD-FOUND-IT") > strings.Index(second, "what now") {
		t.Errorf("the held result must come before the user's prompt:\n%s", second)
	}
	if n := strings.Count(strings.Join(reqs[3], "\n"), "CHILD-FOUND-IT"); n != 1 {
		t.Errorf("the held result appears %d times in the third prompt's history, want once", n)
	}
}
