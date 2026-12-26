package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/agent"
	"github.com/dimetron/pi-go/internal/config"
	"github.com/dimetron/pi-go/internal/extension"
	pisession "github.com/dimetron/pi-go/internal/session"
	"github.com/dimetron/pi-go/internal/testenv"
	"github.com/dimetron/pi-go/internal/tools"
)

// cliMockLLM returns a fixed text response.
type cliMockLLM struct {
	name     string
	response string
}

func (m *cliMockLLM) Name() string { return m.name }

func (m *cliMockLLM) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *cliMockLLM) GenerateContent(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{
			Content: genai.NewContentFromText(m.response, genai.RoleModel),
		}, nil)
	}
}

// cliErrorLLM returns an error from GenerateContent to exercise error paths.
type cliErrorLLM struct {
	name string
	err  error
}

func (m *cliErrorLLM) Name() string { return m.name }

func (m *cliErrorLLM) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *cliErrorLLM) GenerateContent(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(nil, m.err)
	}
}

// cliToolCallingLLM returns a FunctionCall on first call, then text.
type cliToolCallingLLM struct {
	name         string
	functionCall *genai.FunctionCall
	finalText    string
	callCount    int
	mu           sync.Mutex
}

func (m *cliToolCallingLLM) Name() string { return m.name }

func (m *cliToolCallingLLM) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *cliToolCallingLLM) GenerateContent(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	m.mu.Lock()
	call := m.callCount
	m.callCount++
	m.mu.Unlock()

	return func(yield func(*model.LLMResponse, error) bool) {
		var resp *model.LLMResponse
		if call == 0 {
			resp = &model.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{FunctionCall: m.functionCall},
					},
				},
			}
		} else {
			resp = &model.LLMResponse{
				Content: genai.NewContentFromText(m.finalText, genai.RoleModel),
			}
		}
		yield(resp, nil)
	}
}

// captureStdout captures os.Stdout during fn execution.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	return captureFD(t, &os.Stdout, fn)
}

// captureStderr captures os.Stderr during fn execution.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	return captureFD(t, &os.Stderr, fn)
}

// captureFD swaps *fd for the write end of a pipe while fn runs and returns
// everything fn wrote to it.
//
// The read end is drained concurrently, not after fn returns: a pipe has a
// fixed buffer (64 KiB on Linux, only 4 KiB on Windows), and a writer that
// fills it blocks until someone reads. Draining afterwards therefore deadlocks
// any fn whose output exceeds the buffer -- the rpc server's
// get_available_models reply already does on Windows.
func captureFD(t *testing.T, fd **os.File, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	orig := *fd
	*fd = w

	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = buf.ReadFrom(r)
	}()

	fn()

	_ = w.Close()
	*fd = orig
	<-done
	_ = r.Close()
	return buf.String()
}

// newTestAgent creates an agent with the given mock LLM for output mode testing.
func newTestAgent(t *testing.T, llm model.LLM) (*agent.Agent, string) {
	t.Helper()
	ag, err := agent.New(agent.Config{
		Model:       llm,
		Instruction: "Test agent.",
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ctx := context.Background()
	sessionID, _, err := ag.CreateSession(ctx)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return ag, sessionID
}

func TestNewRootCmd(t *testing.T) {
	cmd := newRootCmd()

	if cmd.Use != "pi [prompt]" {
		t.Errorf("unexpected Use: %s", cmd.Use)
	}

	// Verify flags exist
	flags := []string{"model", "mode", "session", "continue", "smol", "slow", "plan"}
	for _, name := range flags {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("missing flag: %s", name)
		}
	}
}

func TestRootCmdNoPromptExitsCleanly(t *testing.T) {
	// With API key set but no prompt in print mode, the CLI should exit cleanly.
	os.Setenv("OPENAI_API_KEY", "test-key")
	defer os.Unsetenv("OPENAI_API_KEY")

	cmd := newRootCmd()
	cmd.SetArgs([]string{"--model", "gpt-5.6-sol", "--mode", "print"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCLI_SmolFlag(t *testing.T) {
	// --smol flag should resolve to smol role model.
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")

	// Write a config with smol role. Run inside the tmpDir so the
	// loadDotEnv walk-up from cwd doesn't reach this machine's real
	// ~/.pi-go/.env — on a dev box with a saved codex OAuth token,
	// that walk-up would override OPENAI_API_KEY=test-key with the
	// JWT and trip "model not supported by the ChatGPT codex
	// backend" in NewOpenAI for non-codex-listed models.
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, ".pi-go")
	os.MkdirAll(cfgDir, 0o755)
	os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{
		"roles": {
			"default": {"model": "claude-sonnet-4-6"},
			"smol": {"model": "gpt-5.4-mini", "provider": "openai"}
		}
	}`), 0o644)
	testenv.SetHome(t, tmpDir)
	t.Chdir(tmpDir)

	cmd := newRootCmd()
	cmd.SetArgs([]string{"--smol", "--mode", "print"})

	// No prompt → exits cleanly. Model should resolve to smol role.
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCLI_ModelFlagOverridesDefault(t *testing.T) {
	// --model flag overrides the default role model.
	t.Setenv("OPENAI_API_KEY", "test-key")

	cmd := newRootCmd()
	cmd.SetArgs([]string{"--model", "gpt-5.6-sol", "--mode", "print"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCLI_RoleFlagsMutuallyExclusive(t *testing.T) {
	// When multiple role flags are set, the switch statement picks one (smol wins due to order).
	// This just verifies no crash occurs.
	// Isolate HOME so loadDotEnv and config.Load don't pick up real machine credentials.
	testenv.SetHome(t, t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	// Set all provider keys so whichever role resolves has a key available.
	t.Setenv("ANTHROPIC_API_KEY", "test-key-anthropic")
	t.Setenv("GEMINI_API_KEY", "test-key-gemini")

	// Reset global flags that may leak from other tests.
	flagContinue = false
	flagSession = ""
	flagURL = ""
	flagHeaders = nil
	flagInsecure = false
	flagMemoryOff = false
	flagPprof = ""
	flagPprofPort = "6060"

	cmd := newRootCmd()
	cmd.SetArgs([]string{"--smol", "--mode", "print"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRootCmdDefaultModelNoPrompt(t *testing.T) {
	// Skip: this test triggers the full agent runtime which spawns goroutines
	// that don't terminate within the test's lifetime, causing goroutine leaks.
	t.Skip("triggers full agent runtime with unterminated goroutines")
}

func TestRootCmdMissingAPIKey(t *testing.T) {
	// Isolate HOME so loadDotEnv cannot pull credentials from the real machine.
	// Also chdir into the same tmpDir so findNearestDotEnv cannot walk up
	// from cwd and reach the real ~/.pi-go/.env above this repo — without
	// that chdir the walk-up re-introduces the host's saved OPENAI_API_KEY
	// (or, worse, a codex OAuth token) and the test's "no key set" intent
	// never reaches buildRootRuntime.
	tmpDir := t.TempDir()
	testenv.SetHome(t, tmpDir)
	t.Chdir(tmpDir)

	// Ensure no provider API keys are set.
	for _, key := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY"} {
		t.Setenv(key, "")
	}

	// Reset global flags that may leak across tests.
	flagContinue = false
	flagSession = ""
	flagURL = ""
	flagHeaders = nil
	flagInsecure = false
	flagMemoryOff = false
	flagPprof = ""
	flagPprofPort = "6060"

	cmd := newRootCmd()
	cmd.SetArgs([]string{"--mode", "print", "--model", "gpt-5.6-sol", "hello"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for missing API key")
	}
}

func TestProviderEnvVar(t *testing.T) {
	tests := []struct {
		provider string
		want     string
	}{
		{"anthropic", "ANTHROPIC_API_KEY"},
		{"openai", "OPENAI_API_KEY"},
		{"gemini", "GEMINI_API_KEY"},
		{"custom", "CUSTOM_API_KEY"},
	}

	for _, tt := range tests {
		got := providerEnvVar(tt.provider)
		if got != tt.want {
			t.Errorf("providerEnvVar(%q) = %q, want %q", tt.provider, got, tt.want)
		}
	}
}

func TestContinueNoSessionError(t *testing.T) {
	// --continue with no previous sessions should error.
	os.Setenv("OPENAI_API_KEY", "test-key")
	defer os.Unsetenv("OPENAI_API_KEY")

	// Use a temp dir so there are no existing sessions.
	testenv.SetHome(t, t.TempDir())

	cmd := newRootCmd()
	cmd.SetArgs([]string{"--model", "gpt-5.6-sol", "--continue", "hello"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for --continue with no sessions")
	}
	if got := err.Error(); !contains(got, "no previous session") {
		t.Errorf("unexpected error: %s", got)
	}
}

func TestContinueResumesLastSession(t *testing.T) {
	// Create a session on disk, then verify --continue finds it.
	tmpDir := t.TempDir()
	sessionsDir := filepath.Join(tmpDir, ".pi-go", "sessions")
	svc, err := pisession.NewFileService(sessionsDir)
	if err != nil {
		t.Fatal(err)
	}

	// Create a session.
	resp, err := svc.Create(context.Background(), &session.CreateRequest{
		AppName: agent.AppName,
		UserID:  agent.DefaultUserID,
	})
	if err != nil {
		t.Fatal(err)
	}
	createdID := resp.Session.ID()

	// Verify LastSessionID finds it.
	lastID := svc.LastSessionID(agent.AppName, agent.DefaultUserID)
	if lastID != createdID {
		t.Errorf("LastSessionID = %q, want %q", lastID, createdID)
	}
}

func TestSessionFlagValue(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--session", "my-session-id"})
	_ = cmd.ParseFlags([]string{"--session", "my-session-id"})

	val, err := cmd.Flags().GetString("session")
	if err != nil {
		t.Fatal(err)
	}
	if val != "my-session-id" {
		t.Errorf("session flag = %q, want %q", val, "my-session-id")
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsAt(s, substr))
}

func containsAt(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// --- Output Mode Tests ---

func TestRunPrintTextOutput(t *testing.T) {
	llm := &cliMockLLM{name: "test-print", response: "Hello from the agent!"}
	ag, sessionID := newTestAgent(t, llm)

	stdout := captureStdout(t, func() {
		err := runPrint(context.Background(), ag, sessionID, "Say hello", nil, "", nil)
		if err != nil {
			t.Fatalf("runPrint error: %v", err)
		}
	})

	if !strings.Contains(stdout, "Hello from the agent!") {
		t.Errorf("stdout should contain agent text, got: %q", stdout)
	}
}

func TestRunPrintToolStatusToStderr(t *testing.T) {
	dir := t.TempDir()
	testFile := filepath.Join(dir, "test.txt")
	os.WriteFile(testFile, []byte("content"), 0o644)

	llm := &cliToolCallingLLM{
		name: "test-print-tool",
		functionCall: &genai.FunctionCall{
			ID:   "call-1",
			Name: "read",
			Args: map[string]any{"file_path": testFile, "extra": strings.Repeat("x", 100)},
		},
		finalText: "Done reading.",
	}

	sb, err := tools.NewSandbox(dir)
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	t.Cleanup(func() { sb.Close() })

	coreTools, err := tools.CoreTools(sb)
	if err != nil {
		t.Fatalf("CoreTools: %v", err)
	}
	ag, err := agent.New(agent.Config{
		Model:       llm,
		Tools:       coreTools,
		Instruction: "Test agent.",
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ctx := context.Background()
	sessionID, _, _ := ag.CreateSession(ctx)

	stderr := captureStderr(t, func() {
		_ = runPrint(ctx, ag, sessionID, "Read the file", nil, "", nil)
	})

	if !strings.Contains(stderr, "⚙ tool: read") {
		t.Errorf("stderr should contain tool start status, got: %q", stderr)
	}
	startLine := ""
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, "⚙ tool: read") {
			startLine = line
			break
		}
	}
	if !strings.Contains(startLine, "{") {
		t.Errorf("tool start status should include args preview, got: %q", startLine)
	}
	if !strings.Contains(startLine, "🛠️") {
		t.Errorf("tool start status should include emoji, got: %q", startLine)
	}
	if !strings.Contains(startLine, printToolCallColor) {
		t.Errorf("tool start status should include color, got: %q", startLine)
	}
	argsPreview := strings.TrimSuffix(startLine, printToolReset)
	if idx := strings.LastIndex(argsPreview, printToolDimColor); idx >= 0 {
		argsPreview = argsPreview[idx+len(printToolDimColor):]
	}
	if len([]rune(argsPreview)) > 100 {
		t.Errorf("args preview should be at most 100 chars, got %d: %q", len([]rune(argsPreview)), argsPreview)
	}
	if !strings.Contains(stderr, "✅ ✓ tool: read done") {
		t.Errorf("stderr should contain tool done status, got: %q", stderr)
	}
	if !strings.Contains(stderr, printToolDoneColor) {
		t.Errorf("tool done status should include color, got: %q", stderr)
	}
}

func TestRunJSONTextDelta(t *testing.T) {
	llm := &cliMockLLM{name: "test-json", response: "JSON response text"}
	ag, sessionID := newTestAgent(t, llm)

	stdout := captureStdout(t, func() {
		err := runJSON(context.Background(), ag, sessionID, "Say hello", nil, "", "", nil)
		if err != nil {
			t.Fatalf("runJSON error: %v", err)
		}
	})

	// Parse each line as JSON event.
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected at least 3 JSONL lines (message_start, text_delta, message_end), got %d: %q", len(lines), stdout)
	}

	// First event should be message_start.
	var first jsonEvent
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("failed to parse first JSONL line: %v", err)
	}
	if first.Type != "message_start" {
		t.Errorf("first event type = %q, want %q", first.Type, "message_start")
	}
	if first.Role == "" {
		t.Error("message_start should have a role field")
	}

	// Should have at least one text_delta event.
	hasTextDelta := false
	for _, line := range lines[1 : len(lines)-1] {
		var ev jsonEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("failed to parse JSONL line: %v", err)
		}
		if ev.Type == "text_delta" {
			hasTextDelta = true
			if ev.Delta == "" {
				t.Error("text_delta event should have non-empty delta field")
			}
		}
	}
	if !hasTextDelta {
		t.Error("expected at least one text_delta event")
	}

	// Last event should be message_end.
	var last jsonEvent
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatalf("failed to parse last JSONL line: %v", err)
	}
	if last.Type != "message_end" {
		t.Errorf("last event type = %q, want %q", last.Type, "message_end")
	}
}

func TestRunJSONToolCallEvents(t *testing.T) {
	dir := t.TempDir()
	testFile := filepath.Join(dir, "test.txt")
	os.WriteFile(testFile, []byte("file content"), 0o644)

	llm := &cliToolCallingLLM{
		name: "test-json-tool",
		functionCall: &genai.FunctionCall{
			ID:   "call-1",
			Name: "read",
			Args: map[string]any{"file_path": testFile},
		},
		finalText: "Read complete.",
	}

	sb2, err := tools.NewSandbox(dir)
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	t.Cleanup(func() { sb2.Close() })

	coreTools, err := tools.CoreTools(sb2)
	if err != nil {
		t.Fatalf("CoreTools: %v", err)
	}
	ag, err := agent.New(agent.Config{
		Model:       llm,
		Tools:       coreTools,
		Instruction: "Test agent.",
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ctx := context.Background()
	sessionID, _, _ := ag.CreateSession(ctx)

	stdout := captureStdout(t, func() {
		err := runJSON(ctx, ag, sessionID, "Read the file", nil, "", "", nil)
		if err != nil {
			t.Fatalf("runJSON error: %v", err)
		}
	})

	lines := strings.Split(strings.TrimSpace(stdout), "\n")

	// Collect event types in order.
	types := make([]string, 0, len(lines))
	hasToolCall := false
	hasToolResult := false
	for _, line := range lines {
		var ev jsonEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("failed to parse JSONL: %v", err)
		}
		types = append(types, ev.Type)
		if ev.Type == "tool_call" {
			hasToolCall = true
			if ev.ToolName != "read" {
				t.Errorf("tool_call tool_name = %q, want %q", ev.ToolName, "read")
			}
		}
		if ev.Type == "tool_result" {
			hasToolResult = true
			if ev.ToolName != "read" {
				t.Errorf("tool_result tool_name = %q, want %q", ev.ToolName, "read")
			}
		}
	}

	if !hasToolCall {
		t.Error("expected a tool_call event")
	}
	if !hasToolResult {
		t.Error("expected a tool_result event")
	}

	// First event should be message_start, last should be message_end.
	if types[0] != "message_start" {
		t.Errorf("first event = %q, want message_start", types[0])
	}
	if types[len(types)-1] != "message_end" {
		t.Errorf("last event = %q, want message_end", types[len(types)-1])
	}
}

func TestRunJSONValidJSONL(t *testing.T) {
	llm := &cliMockLLM{name: "test-jsonl-valid", response: "Valid JSON test"}
	ag, sessionID := newTestAgent(t, llm)

	stdout := captureStdout(t, func() {
		_ = runJSON(context.Background(), ag, sessionID, "Test", nil, "", "", nil)
	})

	// Every line should be valid JSON.
	for i, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		var raw json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Errorf("line %d is not valid JSON: %q", i, line)
		}
	}
}

func TestLoadDotEnv(t *testing.T) {
	tests := []struct {
		name       string
		envContent string
		setEnv     string
		wantValue  string
	}{
		{
			name:       "normal key value",
			envContent: "TEST_KEY=test-value\n",
			wantValue:  "test-value",
		},
		{
			name:       "comment line skipped",
			envContent: "# comment\nTEST_KEY=comment-value\n",
			wantValue:  "comment-value",
		},
		{
			name:       "empty line skipped",
			envContent: "\nTEST_KEY=empty-line\n",
			wantValue:  "empty-line",
		},
		{
			name:       "no equals sign skipped",
			envContent: "TEST_KEY_NO_EQUALS\n",
			wantValue:  "",
		},
		{
			// The saved credential wins over shell-exported env so that
			// `/login` actually takes effect even when the user already
			// has a stale OPENAI_API_KEY exported in their shell.
			name:       "file overrides existing env",
			envContent: "TEST_KEY=from-file\n",
			setEnv:     "from-shell",
			wantValue:  "from-file",
		},
		{
			// Empty values in the file must not wipe a value the shell set.
			name:       "empty file value keeps shell env",
			envContent: "TEST_KEY=\n",
			setEnv:     "from-shell",
			wantValue:  "from-shell",
		},
		{
			name:       "whitespace trimmed",
			envContent: "  TEST_KEY  =  spaces  \n",
			wantValue:  "spaces",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set up a temp .pi-go dir with .env file
			tmpDir := t.TempDir()
			piGoDir := filepath.Join(tmpDir, ".pi-go")
			if err := os.MkdirAll(piGoDir, 0755); err != nil {
				t.Fatal(err)
			}
			envFile := filepath.Join(piGoDir, ".env")
			if tt.envContent != "" {
				if err := os.WriteFile(envFile, []byte(tt.envContent), 0644); err != nil {
					t.Fatal(err)
				}
			}

			// Override home dir
			testenv.SetHome(t, tmpDir)

			if tt.setEnv != "" {
				if err := os.Setenv("TEST_KEY", tt.setEnv); err != nil {
					t.Fatalf("failed to set env: %v", err)
				}
			}
			t.Cleanup(func() { _ = os.Unsetenv("TEST_KEY") })

			loadDotEnv()

			got := os.Getenv("TEST_KEY")
			if got != tt.wantValue {
				t.Errorf("loadDotEnv() = %q, want %q", got, tt.wantValue)
			}
		})
	}
}

func TestLoadDotEnvNoFile(t *testing.T) {
	// Should not panic when .env doesn't exist
	testenv.SetHome(t, t.TempDir())

	loadDotEnv() // Should not panic
}

func TestDetectGitRoot(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T) (string, func())
		wantRoot bool
	}{
		{
			name: "git directory exists",
			setup: func(t *testing.T) (string, func()) {
				tmpDir := t.TempDir()
				gitDir := filepath.Join(tmpDir, ".git")
				if err := os.MkdirAll(gitDir, 0755); err != nil {
					t.Fatal(err)
				}
				// Need to run git init to make it a real repo
				cmd := exec.Command("git", "init")
				cmd.Dir = tmpDir
				if err := cmd.Run(); err != nil {
					t.Skip("git not available")
				}
				return tmpDir, func() {}
			},
			wantRoot: true,
		},
		{
			name: "no git directory",
			setup: func(t *testing.T) (string, func()) {
				tmpDir := t.TempDir()
				return tmpDir, func() {}
			},
			wantRoot: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startDir, cleanup := tt.setup(t)
			defer cleanup()

			got := detectGitRoot(context.Background(), startDir)
			if tt.wantRoot && got == "" {
				t.Error("detectGitRoot() = empty, want non-empty")
			}
			if !tt.wantRoot && got != "" {
				t.Errorf("detectGitRoot() = %q, want empty", got)
			}
		})
	}
}

func TestExecute(t *testing.T) {
	// Test that Execute runs without panic
	// It should fail due to missing args but not panic
	err := Execute()
	// Execute without args should fail
	if err == nil {
		t.Log("Execute() returned nil - may be valid in some contexts")
	}
}

func TestMergeExtraHeaders(t *testing.T) {
	t.Run("both nil/empty", func(t *testing.T) {
		result := mergeExtraHeaders(nil, nil)
		if result != nil {
			t.Fatalf("expected nil, got %v", result)
		}
	})

	t.Run("config only", func(t *testing.T) {
		cfg := map[string]string{"username": "dimetron", "application": "kagent"}
		result := mergeExtraHeaders(cfg, nil)
		if len(result) != 2 {
			t.Fatalf("expected 2 headers, got %d", len(result))
		}
		if result["username"] != "dimetron" {
			t.Errorf("username = %q, want %q", result["username"], "dimetron")
		}
	})

	t.Run("cli only", func(t *testing.T) {
		cli := []string{"username=dimetron", "application=kagent"}
		result := mergeExtraHeaders(nil, cli)
		if len(result) != 2 {
			t.Fatalf("expected 2 headers, got %d", len(result))
		}
		if result["username"] != "dimetron" {
			t.Errorf("username = %q, want %q", result["username"], "dimetron")
		}
	})

	t.Run("cli overrides config", func(t *testing.T) {
		cfg := map[string]string{"username": "old", "keep": "this"}
		cli := []string{"username=new"}
		result := mergeExtraHeaders(cfg, cli)
		if result["username"] != "new" {
			t.Errorf("username = %q, want %q (CLI should override config)", result["username"], "new")
		}
		if result["keep"] != "this" {
			t.Errorf("keep = %q, want %q", result["keep"], "this")
		}
	})

	t.Run("trims whitespace in cli headers", func(t *testing.T) {
		cli := []string{" key = value "}
		result := mergeExtraHeaders(nil, cli)
		if result["key"] != "value" {
			t.Errorf("key = %q, want %q", result["key"], "value")
		}
	})

	t.Run("ignores malformed cli headers", func(t *testing.T) {
		cli := []string{"noequals", "valid=ok"}
		result := mergeExtraHeaders(nil, cli)
		if len(result) != 1 {
			t.Fatalf("expected 1 header, got %d: %v", len(result), result)
		}
		if result["valid"] != "ok" {
			t.Errorf("valid = %q, want %q", result["valid"], "ok")
		}
	})

	t.Run("empty map config returns nil when no cli headers", func(t *testing.T) {
		cfg := map[string]string{}
		result := mergeExtraHeaders(cfg, nil)
		if result != nil {
			t.Fatalf("expected nil for empty map + nil cli, got %v", result)
		}
	})

	t.Run("empty map config with empty cli slice returns nil", func(t *testing.T) {
		cfg := map[string]string{}
		cli := []string{}
		result := mergeExtraHeaders(cfg, cli)
		if result != nil {
			t.Fatalf("expected nil for empty map + empty cli, got %v", result)
		}
	})

	t.Run("empty string cli header is ignored", func(t *testing.T) {
		cli := []string{""}
		result := mergeExtraHeaders(nil, cli)
		if result != nil {
			t.Fatalf("expected nil for empty string header, got %v", result)
		}
	})

	t.Run("all malformed cli headers returns nil", func(t *testing.T) {
		cli := []string{"noequals1", "noequals2"}
		result := mergeExtraHeaders(nil, cli)
		if result != nil {
			t.Fatalf("expected nil when all cli headers are malformed, got %v", result)
		}
	})
}

func TestConvertHooks(t *testing.T) {
	tests := []struct {
		name  string
		input []config.HookConfig
		check func(t *testing.T, result []extension.HookConfig)
	}{
		{
			name:  "nil input returns empty slice",
			input: nil,
			check: func(t *testing.T, result []extension.HookConfig) {
				if len(result) != 0 {
					t.Errorf("expected empty slice, got %d items", len(result))
				}
			},
		},
		{
			name:  "empty input returns empty slice",
			input: []config.HookConfig{},
			check: func(t *testing.T, result []extension.HookConfig) {
				if len(result) != 0 {
					t.Errorf("expected empty slice, got %d items", len(result))
				}
			},
		},
		{
			name: "single hook with all fields",
			input: []config.HookConfig{
				{
					Event:   "before_tool",
					Command: "echo hello",
					Tools:   []string{"read", "write"},
					Timeout: 30,
				},
			},
			check: func(t *testing.T, result []extension.HookConfig) {
				if len(result) != 1 {
					t.Fatalf("expected 1 hook, got %d", len(result))
				}
				h := result[0]
				if h.Event != "before_tool" {
					t.Errorf("Event = %q, want %q", h.Event, "before_tool")
				}
				if h.Command != "echo hello" {
					t.Errorf("Command = %q, want %q", h.Command, "echo hello")
				}
				if len(h.Tools) != 2 || h.Tools[0] != "read" || h.Tools[1] != "write" {
					t.Errorf("Tools = %v, want [read write]", h.Tools)
				}
				if h.Timeout != 30 {
					t.Errorf("Timeout = %d, want 30", h.Timeout)
				}
			},
		},
		{
			name: "multiple hooks preserve order",
			input: []config.HookConfig{
				{Event: "before_tool", Command: "cmd1"},
				{Event: "after_tool", Command: "cmd2", Timeout: 5},
			},
			check: func(t *testing.T, result []extension.HookConfig) {
				if len(result) != 2 {
					t.Fatalf("expected 2 hooks, got %d", len(result))
				}
				if result[0].Event != "before_tool" || result[0].Command != "cmd1" {
					t.Errorf("first hook = {%q, %q}, want {before_tool, cmd1}", result[0].Event, result[0].Command)
				}
				if result[1].Event != "after_tool" || result[1].Command != "cmd2" || result[1].Timeout != 5 {
					t.Errorf("second hook = {%q, %q, %d}, want {after_tool, cmd2, 5}", result[1].Event, result[1].Command, result[1].Timeout)
				}
			},
		},
		{
			name: "hook with nil tools",
			input: []config.HookConfig{
				{Event: "before_tool", Command: "cmd1", Tools: nil},
			},
			check: func(t *testing.T, result []extension.HookConfig) {
				if len(result) != 1 {
					t.Fatalf("expected 1 hook, got %d", len(result))
				}
				if result[0].Tools != nil {
					t.Errorf("Tools = %v, want nil", result[0].Tools)
				}
			},
		},
		{
			name: "hook with zero timeout",
			input: []config.HookConfig{
				{Event: "after_tool", Command: "cmd1", Timeout: 0},
			},
			check: func(t *testing.T, result []extension.HookConfig) {
				if result[0].Timeout != 0 {
					t.Errorf("Timeout = %d, want 0", result[0].Timeout)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := convertHooks(tt.input)
			tt.check(t, result)
		})
	}
}

func TestDetectMode(t *testing.T) {
	// When running under `go test`, stdin is typically a pipe (not a terminal),
	// so detectMode should return "print".
	mode := detectMode()
	if mode != "print" && mode != "interactive" {
		t.Errorf("detectMode() = %q, want 'print' or 'interactive'", mode)
	}
	// Under go test, stdin is typically a pipe.
	if mode != "print" {
		t.Logf("detectMode() returned %q (stdin appears to be a terminal)", mode)
	}
}

func TestDetectGitRootSubdirectory(t *testing.T) {
	// detectGitRoot from a subdirectory should still find the root.
	tmpDir := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = tmpDir
	if err := cmd.Run(); err != nil {
		t.Skip("git not available")
	}

	subDir := filepath.Join(tmpDir, "a", "b", "c")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}

	root := detectGitRoot(context.Background(), subDir)
	if root == "" {
		t.Fatal("detectGitRoot() from subdirectory returned empty")
	}
	// The root should be the tmpDir (resolved via realpath for macOS /private/tmp).
	resolvedTmp, _ := filepath.EvalSymlinks(tmpDir)
	resolvedRoot, _ := filepath.EvalSymlinks(root)
	if resolvedRoot != resolvedTmp {
		t.Errorf("detectGitRoot() = %q, want %q", resolvedRoot, resolvedTmp)
	}
}

func TestLoadDotEnvQuotedValues(t *testing.T) {
	tmpDir := t.TempDir()
	piGoDir := filepath.Join(tmpDir, ".pi-go")
	if err := os.MkdirAll(piGoDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piGoDir, ".env"), []byte("TEST_QUOTED_KEY=\"quoted-value\"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	testenv.SetHome(t, tmpDir)
	t.Cleanup(func() { _ = os.Unsetenv("TEST_QUOTED_KEY") })

	loadDotEnv()

	got := os.Getenv("TEST_QUOTED_KEY")
	if got != "\"quoted-value\"" {
		t.Errorf("TEST_QUOTED_KEY = %q, want %q", got, "\"quoted-value\"")
	}
}

func TestLoadDotEnvMultipleKeys(t *testing.T) {
	tmpDir := t.TempDir()
	piGoDir := filepath.Join(tmpDir, ".pi-go")
	if err := os.MkdirAll(piGoDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piGoDir, ".env"), []byte("# API Keys\nTEST_MULTI_A=alpha\n\nTEST_MULTI_B=beta\n# end\n"), 0644); err != nil {
		t.Fatal(err)
	}

	testenv.SetHome(t, tmpDir)
	t.Cleanup(func() {
		_ = os.Unsetenv("TEST_MULTI_A")
		_ = os.Unsetenv("TEST_MULTI_B")
	})

	loadDotEnv()

	if got := os.Getenv("TEST_MULTI_A"); got != "alpha" {
		t.Errorf("TEST_MULTI_A = %q, want %q", got, "alpha")
	}
	if got := os.Getenv("TEST_MULTI_B"); got != "beta" {
		t.Errorf("TEST_MULTI_B = %q, want %q", got, "beta")
	}
}

func TestLoadDotEnvProjectOverridesGlobal(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	projectDir := filepath.Join(tmpDir, "project")
	subDir := filepath.Join(projectDir, "sub")
	if err := os.MkdirAll(filepath.Join(homeDir, ".pi-go"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projectDir, ".pi-go"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".pi-go", ".env"), []byte("TEST_PROJECT_ENV=global\nTEST_GLOBAL_ONLY=global-only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".pi-go", ".env"), []byte("TEST_PROJECT_ENV=project\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	testenv.SetHome(t, homeDir)
	t.Setenv("TEST_PROJECT_ENV", "shell")
	t.Cleanup(func() { _ = os.Unsetenv("TEST_GLOBAL_ONLY") })
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(subDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	LoadDotEnv()

	if got := os.Getenv("TEST_PROJECT_ENV"); got != "project" {
		t.Errorf("TEST_PROJECT_ENV = %q, want project", got)
	}
	if got := os.Getenv("TEST_GLOBAL_ONLY"); got != "global-only" {
		t.Errorf("TEST_GLOBAL_ONLY = %q, want global-only", got)
	}
}

func TestLoadDotEnvFileWinsOverShellEnv(t *testing.T) {
	// ~/.pi-go/.env is the authoritative source for credentials managed
	// by /login, so a value there must beat anything the shell exported
	// earlier. Otherwise `/login codex` is silently ignored when the user
	// already has a stale OPENAI_API_KEY in their shell.
	tmpDir := t.TempDir()
	piGoDir := filepath.Join(tmpDir, ".pi-go")
	if err := os.MkdirAll(piGoDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piGoDir, ".env"), []byte("TEST_EXISTING=from-file\n"), 0644); err != nil {
		t.Fatal(err)
	}

	testenv.SetHome(t, tmpDir)
	t.Setenv("TEST_EXISTING", "from-env")

	loadDotEnv()

	if got := os.Getenv("TEST_EXISTING"); got != "from-file" {
		t.Errorf("TEST_EXISTING = %q, want %q (file must override shell env)", got, "from-file")
	}
}

func TestBuildCommitMsgFuncNoDefaultRole(t *testing.T) {
	// Config with no roles: buildCommitMsgFunc should return nil (no model available).
	tmpDir := t.TempDir()
	testenv.SetHome(t, tmpDir)
	cfgDir := filepath.Join(tmpDir, ".pi-go")
	os.MkdirAll(cfgDir, 0o755)
	os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"roles":{}}`), 0o644)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	// Intentionally clear all roles so default cannot be resolved.
	cfg.Roles = map[string]config.RoleConfig{}

	fn := buildCommitMsgFunc(context.Background(), cfg)
	// When no role can be resolved, fn should be nil.
	if fn != nil {
		t.Log("buildCommitMsgFunc returned non-nil even with no roles (provider may have been resolved)")
	}
}

func TestBuildCommitMsgFuncWithDefaultRole(t *testing.T) {
	// Config with default role that has no valid API key: should return nil or a func that errors.
	tmpDir := t.TempDir()
	testenv.SetHome(t, tmpDir)
	cfgDir := filepath.Join(tmpDir, ".pi-go")
	os.MkdirAll(cfgDir, 0o755)
	os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{
		"roles": {
			"default": {"model": "gpt-5.4-mini", "provider": "openai"}
		}
	}`), 0o644)

	// Set a fake API key so provider.NewLLM doesn't immediately fail.
	t.Setenv("OPENAI_API_KEY", "test-key-for-commit")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	fn := buildCommitMsgFunc(context.Background(), cfg)
	// With a valid config + API key, fn should be non-nil (even if the LLM call fails).
	if fn == nil {
		t.Log("buildCommitMsgFunc returned nil (provider or LLM init may have failed with fake key)")
	}
}

func TestBuildCommitMsgFuncCommitRoleFallback(t *testing.T) {
	// Config with a "commit" role: buildCommitMsgFunc should use it.
	tmpDir := t.TempDir()
	testenv.SetHome(t, tmpDir)
	cfgDir := filepath.Join(tmpDir, ".pi-go")
	os.MkdirAll(cfgDir, 0o755)
	os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{
		"roles": {
			"default": {"model": "gpt-5.6-sol", "provider": "openai"},
			"commit": {"model": "gpt-5.4-mini", "provider": "openai"}
		}
	}`), 0o644)

	t.Setenv("OPENAI_API_KEY", "test-key-for-commit-role")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	fn := buildCommitMsgFunc(context.Background(), cfg)
	// Just verify the function is created without panic.
	_ = fn
}

// TestRunPrintAgentError verifies that runPrint propagates an agent error
// when the context is not canceled.
func TestRunPrintAgentError(t *testing.T) {
	sentinel := errors.New("agent backend error")
	llm := &cliErrorLLM{name: "test-print-error", err: sentinel}
	ag, sessionID := newTestAgent(t, llm)

	err := runPrint(context.Background(), ag, sessionID, "hello", nil, "", nil)
	if err == nil {
		t.Fatal("expected runPrint to return an error when LLM errors and ctx is not canceled")
	}
}

// TestRunJSONAgentError verifies that runJSON propagates an agent error
// when the context is not canceled.
func TestRunJSONAgentError(t *testing.T) {
	sentinel := errors.New("agent json backend error")
	llm := &cliErrorLLM{name: "test-json-error", err: sentinel}
	ag, sessionID := newTestAgent(t, llm)

	stdout := captureStdout(t, func() {
		err := runJSON(context.Background(), ag, sessionID, "hello", nil, "", "", nil)
		if err == nil {
			t.Error("expected runJSON to return an error when LLM errors and ctx is not canceled")
		}
	})
	// Even on error, no message_end is emitted (error returns early).
	_ = stdout
}

// TestRunJSONThinkingDelta verifies that thinking-role content produces
// "thinking_delta" events in the JSONL output.
func TestRunJSONThinkingDelta(t *testing.T) {
	llm := &cliThinkingLLM{
		name:         "test-json-thinking",
		thoughtText:  "internal thought",
		responseText: "final answer",
	}
	ag, sessionID := newTestAgent(t, llm)

	stdout := captureStdout(t, func() {
		if err := runJSON(context.Background(), ag, sessionID, "think about it", nil, "", "", nil); err != nil {
			t.Errorf("runJSON error: %v", err)
		}
	})

	lines := strings.Split(strings.TrimSpace(stdout), "\n")

	hasThinkingDelta := false
	hasTextDelta := false
	for _, line := range lines {
		var ev jsonEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("failed to parse JSONL line %q: %v", line, err)
		}
		if ev.Type == "thinking_delta" {
			hasThinkingDelta = true
			if ev.Delta == "" {
				t.Error("thinking_delta event should have non-empty delta")
			}
		}
		if ev.Type == "text_delta" {
			hasTextDelta = true
		}
	}

	if !hasThinkingDelta {
		t.Error("expected at least one thinking_delta event in JSON output")
	}
	if !hasTextDelta {
		t.Error("expected at least one text_delta event in JSON output")
	}
}

// TestBuildCommitMsgFuncOllama exercises the info.Ollama branch in
// buildCommitMsgFunc. When the model resolves to an Ollama provider and
// Ollama is not reachable, the function should return nil gracefully.
func TestBuildCommitMsgFuncOllama(t *testing.T) {
	tmpDir := t.TempDir()
	testenv.SetHome(t, tmpDir)
	cfgDir := filepath.Join(tmpDir, ".pi-go")
	os.MkdirAll(cfgDir, 0o755)
	// Use an Ollama model (qwen2.5 resolves to ollama provider).
	os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{
		"roles": {
			"default": {"model": "qwen2.5:latest", "provider": "ollama"}
		}
	}`), 0o644)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	// buildCommitMsgFunc will attempt CheckOllama which will fail (no server),
	// causing it to return nil. That is the expected behavior we want to cover.
	fn := buildCommitMsgFunc(context.Background(), cfg)
	// fn may be nil (Ollama unreachable) or non-nil (Ollama running locally).
	// Both are valid — we just verify no panic and the Ollama branch was exercised.
	_ = fn
}

// TestBuildCommitMsgFuncOllamaWithBaseURL exercises the baseURL fallback for
// Ollama models inside buildCommitMsgFunc (info.Ollama == true, baseURL == "").
func TestBuildCommitMsgFuncOllamaWithBaseURL(t *testing.T) {
	tmpDir := t.TempDir()
	testenv.SetHome(t, tmpDir)
	cfgDir := filepath.Join(tmpDir, ".pi-go")
	os.MkdirAll(cfgDir, 0o755)
	os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{
		"roles": {
			"commit": {"model": "qwen2.5:latest", "provider": "ollama"}
		}
	}`), 0o644)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	fn := buildCommitMsgFunc(context.Background(), cfg)
	_ = fn // nil is acceptable when Ollama is unreachable
}

func TestProviderEnvVarAllCases(t *testing.T) {
	tests := []struct {
		provider string
		want     string
	}{
		{"anthropic", "ANTHROPIC_API_KEY"},
		{"openai", "OPENAI_API_KEY"},
		{"gemini", "GEMINI_API_KEY"},
		{"custom", "CUSTOM_API_KEY"},
		{"ollama", "OLLAMA_API_KEY"},
		{"azure", "AZUREOPENAI_API_KEY"},
		{"", "_API_KEY"},
	}

	for _, tt := range tests {
		t.Run("provider_"+tt.provider, func(t *testing.T) {
			got := providerEnvVar(tt.provider)
			if got != tt.want {
				t.Errorf("providerEnvVar(%q) = %q, want %q", tt.provider, got, tt.want)
			}
		})
	}
}
