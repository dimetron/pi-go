package server

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/appinit"
	"github.com/dimetron/pi-go/internal/config"
)

func TestBuildMCPToolsetsFromCfg_NilMCPReturnsNil(t *testing.T) {
	if ts := appinit.BuildToolsets(config.Config{}); ts != nil {
		t.Fatalf("expected nil toolsets, got %d", len(ts))
	}
}

func TestBuildMCPToolsetsFromCfg_EmptyServersReturnsNil(t *testing.T) {
	cfg := config.Config{MCP: &config.MCPConfig{}}
	if ts := appinit.BuildToolsets(cfg); ts != nil {
		t.Fatalf("expected nil toolsets, got %d", len(ts))
	}
}

func TestBuildMCPToolsetsFromCfg_BuildsOneToolsetPerServer(t *testing.T) {
	cfg := config.Config{
		MCP: &config.MCPConfig{Servers: []config.MCPServer{
			{Name: "cmd-srv", Command: "echo", Args: []string{"hi"}},
			{Name: "url-srv", URL: "https://example.invalid/mcp"},
		}},
	}
	ts := appinit.BuildToolsets(cfg)
	if len(ts) != 2 {
		t.Fatalf("expected 2 toolsets, got %d", len(ts))
	}
	names := []string{ts[0].Name(), ts[1].Name()}
	want := map[string]bool{"cmd-srv": true, "url-srv": true}
	for _, n := range names {
		if !want[n] {
			t.Errorf("unexpected toolset name %q (got names=%v)", n, names)
		}
	}
}

func TestBuildMCPToolsetsFromCfg_SkipsServerWithNeitherCommandNorURL(t *testing.T) {
	cfg := config.Config{
		MCP: &config.MCPConfig{Servers: []config.MCPServer{
			{Name: "broken"},
			{Name: "ok", Command: "echo"},
		}},
	}
	ts := appinit.BuildToolsets(cfg)
	if len(ts) != 1 {
		t.Fatalf("expected 1 toolset (broken skipped), got %d", len(ts))
	}
	if ts[0].Name() != "ok" {
		t.Errorf("expected remaining toolset 'ok', got %q", ts[0].Name())
	}
}

// TestNewPromptHandler_EmptyCWD tests that an empty CWD doesn't crash.
// The handler should fall back to os.Getwd when turn.CWD is empty.
func TestNewPromptHandler_EmptyCWD(t *testing.T) {
	// Provide a valid config loader so we get past the CWD fallback
	// without hitting real file system issues.
	origGetwd := getwd
	var getwdCalled bool
	getwd = func() (string, error) {
		getwdCalled = true
		// Return a valid directory so LoadConfig can work.
		dir := t.TempDir()
		return dir, nil
	}
	defer func() { getwd = origGetwd }()

	handler := NewPromptHandler(RuntimeConfig{
		LoadConfig: func() (config.Config, error) {
			return config.Config{}, errors.New("stop-after-cwd")
		},
	})

	ctx := context.Background()
	turn := PromptTurn{CWD: "", Prompt: "hello"}

	_, err := handler(ctx, turn)

	if !getwdCalled {
		t.Error("expected Getwd to be called for empty CWD")
	}
	if err == nil {
		t.Error("expected error after config load, got nil")
	}
	if err != nil && !strings.Contains(err.Error(), "stop-after-cwd") {
		// Verify we got past CWD handling
		t.Logf("got error (expected after config load): %v", err)
	}
}

// TestNewPromptHandler_LoadConfigError tests that LoadConfig errors are propagated.
func TestNewPromptHandler_LoadConfigError(t *testing.T) {
	wantErr := errors.New("config load failed")

	handler := NewPromptHandler(RuntimeConfig{
		LoadConfig: func() (config.Config, error) {
			return config.Config{}, wantErr
		},
	})

	ctx := context.Background()
	turn := PromptTurn{CWD: t.TempDir(), Prompt: "hello"}

	_, err := handler(ctx, turn)

	if err == nil {
		t.Fatal("expected error, got nil")
	}
	// Error should wrap the loadConfig error
	if !strings.Contains(err.Error(), "loading config") {
		t.Errorf("expected 'loading config' in error, got: %v", err)
	}
}

// TestNewPromptHandler_ModelResolveError tests model resolve failure returns error.
// This happens when ResolveRole returns an error for a missing model.
func TestNewPromptHandler_ModelResolveError(t *testing.T) {
	// Config with a role that has an empty model will cause ResolveRole to fail.
	cfg := config.Config{
		Roles: map[string]config.RoleConfig{
			"default": {Model: ""}, // Empty model causes resolve error
		},
	}

	handler := NewPromptHandler(RuntimeConfig{
		LoadConfig: func() (config.Config, error) {
			return cfg, nil
		},
	})

	ctx := context.Background()
	turn := PromptTurn{CWD: t.TempDir(), Prompt: "hello"}

	_, err := handler(ctx, turn)

	if err == nil {
		t.Fatal("expected error from model resolve, got nil")
	}
	if !strings.Contains(err.Error(), "resolving model role") {
		t.Errorf("expected 'resolving model role' in error, got: %v", err)
	}
}

// clearProviderEnv unsets every provider credential and base URL that
// config.APIKeys and config.BaseURLs read, so a test asserting "no API key"
// cannot pass or fail based on the caller's environment.
//
// Base URLs matter as much as keys: checkProviderCredentials accepts a provider
// with no key at all when a base URL is set (`apiKey == "" && baseURL == ""` is
// the condition), so an exported ANTHROPIC_BASE_URL sends the test down the
// same network path a real key would. Clearing only keys made the test look
// hermetic while leaving that second door open.
//
// t.Setenv restores the previous values on cleanup, so subtests and later tests
// are unaffected.
func clearProviderEnv(t *testing.T) {
	t.Helper()
	envVars := []string{
		// Credentials, from config.APIKeys.
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
		"OPENAI_API_KEY",
		"AZUREOPENAI_API_KEY", "AZURE_OPENAI_API_KEY", "AZURE_API_KEY",
		"GEMINI_API_KEY", "GOOGLE_API_KEY",
		"MISTRAL_API_KEY",
		"XAI_API_KEY",
		"OPENROUTER_API_KEY",
		"OLLAMA_API_KEY", "OLLAMA_API_KEY_1", "OLLAMA_API_KEY_2", "OLLAMA_API_KEY_3",
		"OPENCODE_API_KEY",
		"AGENTGATEWAY_API_KEY",

		// Base URLs, from config.BaseURLs. Any one of these satisfies
		// checkProviderCredentials without a key.
		"ANTHROPIC_BASE_URL",
		"OPENAI_BASE_URL",
		"GEMINI_BASE_URL",
		"MISTRAL_BASE_URL",
		"XAI_BASE_URL",
		"OPENROUTER_BASE_URL",
		"OLLAMA_HOST",
		"OPENCODE_BASE_URL",
		"AGENTGATEWAY_BASE_URL",
	}
	for _, envVar := range envVars {
		t.Setenv(envVar, "")
	}
}

// TestNewPromptHandler_NoAPIKey tests missing API key returns appropriate error.
func TestNewPromptHandler_NoAPIKey(t *testing.T) {
	// Hermetic: checkProviderCredentials reads the process environment through
	// config.APIKeys and config.BaseURLs, so a developer shell or CI runner with
	// either exported would otherwise let this test reach the network and fail
	// for the wrong reason.
	clearProviderEnv(t)

	// A valid anthropic model that requires an API key (not gemini, ollama or
	// azure, which authenticate some other way).
	cfg := config.Config{
		Roles: map[string]config.RoleConfig{
			"default": {Model: "claude-sonnet-4-6"},
		},
	}

	handler := NewPromptHandler(RuntimeConfig{
		LoadConfig: func() (config.Config, error) {
			return cfg, nil
		},
	})

	ctx := context.Background()
	turn := PromptTurn{CWD: t.TempDir(), Prompt: "hello"}

	_, err := handler(ctx, turn)

	if err == nil {
		t.Fatal("expected error for missing API key, got nil")
	}
	// Error should mention the provider and the env var
	if !strings.Contains(err.Error(), "no API key") {
		t.Errorf("expected 'no API key' in error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "anthropic") {
		t.Errorf("expected 'anthropic' provider in error, got: %v", err)
	}
}

// TestProviderEnvVar tests providerEnvVar returns correct env var names.
func TestProviderEnvVar(t *testing.T) {
	tests := []struct {
		provider string
		want     string
	}{
		{"anthropic", "ANTHROPIC_API_KEY"},
		{"openai", "OPENAI_API_KEY"},
		{"azure", "AZUREOPENAI_API_KEY"},
		{"gemini", "GEMINI_API_KEY"},
		{"unknown", "UNKNOWN_API_KEY"},
		{"ollama", "OLLAMA_API_KEY"},
		{"cohere", "COHERE_API_KEY"},
	}

	for _, tc := range tests {
		t.Run(tc.provider, func(t *testing.T) {
			got := providerEnvVar(tc.provider)
			if got != tc.want {
				t.Errorf("providerEnvVar(%q) = %q, want %q", tc.provider, got, tc.want)
			}
		})
	}
}

// TestMergeExtraHeaders tests merging config headers with CLI headers.
func TestMergeExtraHeaders(t *testing.T) {
	t.Run("nil both returns nil", func(t *testing.T) {
		got := mergeExtraHeaders(nil, nil)
		if got != nil {
			t.Errorf("expected nil, got %v", got)
		}
	})

	t.Run("empty both returns nil", func(t *testing.T) {
		got := mergeExtraHeaders(map[string]string{}, []string{})
		if got != nil {
			t.Errorf("expected nil, got %v", got)
		}
	})

	t.Run("cfg headers only", func(t *testing.T) {
		cfgHeaders := map[string]string{"Authorization": "Bearer token", "X-Custom": "value"}
		got := mergeExtraHeaders(cfgHeaders, nil)
		if len(got) != 2 {
			t.Fatalf("expected 2 headers, got %d", len(got))
		}
		if got["Authorization"] != "Bearer token" {
			t.Errorf("Authorization = %q, want %q", got["Authorization"], "Bearer token")
		}
		if got["X-Custom"] != "value" {
			t.Errorf("X-Custom = %q, want %q", got["X-Custom"], "value")
		}
	})

	t.Run("cli headers only", func(t *testing.T) {
		cliHeaders := []string{"Authorization=Bearer cli", "X-Other=value"}
		got := mergeExtraHeaders(nil, cliHeaders)
		if len(got) != 2 {
			t.Fatalf("expected 2 headers, got %d", len(got))
		}
		if got["Authorization"] != "Bearer cli" {
			t.Errorf("Authorization = %q, want %q", got["Authorization"], "Bearer cli")
		}
	})

	t.Run("cli headers override cfg headers", func(t *testing.T) {
		cfgHeaders := map[string]string{"Authorization": "Bearer cfg", "X-Custom": "cfg-value"}
		cliHeaders := []string{"Authorization=Bearer cli", "X-New=cli-value"}
		got := mergeExtraHeaders(cfgHeaders, cliHeaders)
		if got["Authorization"] != "Bearer cli" {
			t.Errorf("Authorization = %q (cli should override), want %q", got["Authorization"], "Bearer cli")
		}
		if got["X-Custom"] != "cfg-value" {
			t.Errorf("X-Custom = %q, want %q", got["X-Custom"], "cfg-value")
		}
		if got["X-New"] != "cli-value" {
			t.Errorf("X-New = %q, want %q", got["X-New"], "cli-value")
		}
	})

	t.Run("header with equals in value", func(t *testing.T) {
		cliHeaders := []string{"Authorization=Bearer token=secret"}
		got := mergeExtraHeaders(nil, cliHeaders)
		if got["Authorization"] != "Bearer token=secret" {
			t.Errorf("Authorization = %q, want %q", got["Authorization"], "Bearer token=secret")
		}
	})

	t.Run("invalid cli header without equals ignored", func(t *testing.T) {
		cliHeaders := []string{"InvalidHeader", "X-Valid=value"}
		got := mergeExtraHeaders(nil, cliHeaders)
		if len(got) != 1 {
			t.Errorf("expected 1 header (invalid ignored), got %d", len(got))
		}
		if got["X-Valid"] != "value" {
			t.Errorf("X-Valid = %q, want %q", got["X-Valid"], "value")
		}
	})
}

// TestDetectGitRootError tests detectGitRoot returns empty string when not in a git repo.
func TestDetectGitRootError(t *testing.T) {
	// Use an empty temp directory that is not a git repository.
	dir := t.TempDir()

	got := detectGitRoot(dir)

	if got != "" {
		t.Errorf("detectGitRoot(%q) = %q, want empty string for non-git dir", dir, got)
	}
}

// TestDetectGitRootSuccess tests detectGitRoot finds git root in a valid repo.
func TestDetectGitRootSuccess(t *testing.T) {
	// Create a temp directory, init a git repo, and verify detectGitRoot finds it.
	dir := t.TempDir()

	// Run git init
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	if err := cmd.Run(); err != nil {
		t.Skipf("skipping: git not available: %v", err)
	}

	got := detectGitRoot(dir)

	if got == "" {
		t.Errorf("detectGitRoot(%q) returned empty, expected a path", dir)
	}
}

// An ACP session must expose fetch_docs for configured llms.txt sources, the
// same as the interactive, one-shot and piagent paths. Without it a session
// would dial such an entry as MCP, fail on the 405, and offer nothing that can
// read the documentation.
func TestBuildToolsetsFromCfgIncludesLLMSSources(t *testing.T) {
	cfg := config.Config{
		LLMS: &config.LLMSConfig{Sources: []config.LLMSSource{
			{Name: "adk", URL: "https://adk.dev/llms.txt"},
		}},
	}
	ts := buildToolsetsFromCfg(cfg, false)
	if len(ts) != 1 {
		t.Fatalf("got %d toolsets, want 1", len(ts))
	}
	if ts[0].Name() != "llms" {
		t.Errorf("toolset = %q, want the llms toolset", ts[0].Name())
	}
}

// Sources inferred from an llms.txt MCP entry reach ACP too — they are not
// stored in the serialized LLMS field, so only LLMSSources sees them.
func TestBuildToolsetsFromCfgIncludesInferredSources(t *testing.T) {
	cfg := config.Config{
		InferredLLMS: []config.LLMSSource{{Name: "adk-docs-mcp", URL: "https://adk.dev/llms.txt"}},
	}
	if ts := buildToolsetsFromCfg(cfg, false); len(ts) != 1 {
		t.Fatalf("got %d toolsets, want the inferred source served", len(ts))
	}
}

func TestBuildToolsetsFromCfgEmpty(t *testing.T) {
	if ts := buildToolsetsFromCfg(config.Config{}, false); ts != nil {
		t.Errorf("got %v, want nil for an empty config", ts)
	}
}

// The A2A harness server runs inside a kagent cluster, so its sessions must
// be able to discover and call sibling agents. Without the toolset a harness
// could only reach agents someone had written into config.json — which is
// exactly the deployment friction the kagent API exists to remove.
func TestBuildToolsetsFromCfgKagentTools(t *testing.T) {
	t.Setenv("KAGENT_API_URL", "http://kagent-controller.kagent:8083")
	t.Setenv("KAGENT_NAMESPACE", "")

	ts := buildToolsetsFromCfg(config.Config{}, true)
	if len(ts) != 1 {
		t.Fatalf("got %d toolsets, want the kagent toolset", len(ts))
	}
	if ts[0].Name() != "kagent" {
		t.Fatalf("toolset = %q, want kagent", ts[0].Name())
	}
	names := map[string]bool{}
	built, err := ts[0].Tools(nil)
	if err != nil {
		t.Fatalf("Tools() = %v", err)
	}
	for _, x := range built {
		names[x.Name()] = true
	}
	for _, want := range []string{"kagent_list_agents", "kagent_create_agent", "kagent_call_agent"} {
		if !names[want] {
			t.Errorf("tool %q not offered by the harness toolset; got %v", want, names)
		}
	}
}

// An editor's ACP backend is not a kagent harness and has no controller to
// talk to, so it must not be handed control-plane tools just because the
// environment happens to carry the variables.
func TestBuildToolsetsFromCfgKagentToolsOffForACP(t *testing.T) {
	t.Setenv("KAGENT_API_URL", "http://kagent-controller.kagent:8083")

	for _, ts := range buildToolsetsFromCfg(config.Config{}, false) {
		if ts.Name() == "kagent" {
			t.Error("an ACP session was given the kagent control-plane toolset")
		}
	}
}

// A harness deployed outside kagent has no controller URL; the toolset is
// omitted rather than offered and broken.
func TestBuildToolsetsFromCfgKagentToolsWithoutController(t *testing.T) {
	t.Setenv("KAGENT_API_URL", "")

	if ts := buildToolsetsFromCfg(config.Config{}, true); len(ts) != 0 {
		t.Errorf("got %v, want no toolset without a controller URL", ts)
	}
}

// The MCP servers an AgentTemplate declares reach a harness only through the
// compiled KAGENT_CONFIG_JSON, so buildToolsetsFromCfg — not just the parser —
// must surface them. This asserts the wiring: if the append in
// buildToolsetsFromCfg is dropped, the parser tests still pass and the harness
// silently loses every declared tool.
func TestBuildToolsetsFromCfgKagentMCPTools(t *testing.T) {
	t.Setenv("KAGENT_API_URL", "")
	t.Setenv(kagentConfigEnv, kagentConfigFixture)

	ts := buildToolsetsFromCfg(config.Config{}, true)
	names := map[string]bool{}
	for _, s := range ts {
		names[s.Name()] = true
	}
	for _, want := range []string{"pull_requests", "repos", "kagent-tools.kagent:8084"} {
		if !names[want] {
			t.Errorf("compiled MCP server %q missing from harness toolset %v", want, names)
		}
	}
}

// An editor's ACP backend has no kagent controller and must not acquire MCP
// servers from a variable that happens to be present in its environment.
func TestBuildToolsetsFromCfgKagentMCPToolsOffForACP(t *testing.T) {
	t.Setenv(kagentConfigEnv, kagentConfigFixture)

	for _, s := range buildToolsetsFromCfg(config.Config{}, false) {
		if s.Name() == "pull_requests" || s.Name() == "repos" {
			t.Errorf("an ACP session was given the compiled kagent MCP server %q", s.Name())
		}
	}
}
