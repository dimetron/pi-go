package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestNewAgentGateway(t *testing.T) {
	llm, err := NewAgentGateway(context.Background(), "deepseek-v4-flash:0731-cloud", "", "", nil)
	if err != nil {
		t.Fatalf("NewAgentGateway error: %v", err)
	}
	if llm == nil {
		t.Fatal("NewAgentGateway returned nil")
	}
	if llm.Name() != "deepseek-v4-flash:0731-cloud" {
		t.Errorf("Name() = %q, want %q", llm.Name(), "deepseek-v4-flash:0731-cloud")
	}
	// agentgateway delegates to the OpenAI-compatible client.
	if _, ok := llm.(*openaiModel); !ok {
		t.Errorf("expected *openaiModel, got %T", llm)
	}
}

func TestNewAgentGateway_CustomBaseURL(t *testing.T) {
	llm, err := NewAgentGateway(context.Background(), "deepseek-v4-flash:0731-cloud", "", "http://localhost:9999", nil)
	if err != nil {
		t.Fatalf("NewAgentGateway with custom baseURL: %v", err)
	}
	if llm.Name() != "deepseek-v4-flash:0731-cloud" {
		t.Errorf("Name() = %q, want %q", llm.Name(), "deepseek-v4-flash:0731-cloud")
	}
}

func TestResolveAgentGateway(t *testing.T) {
	info, err := Resolve("agentgateway/deepseek-v4-flash:0731-cloud")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Provider != "agentgateway" || info.Model != "deepseek-v4-flash:0731-cloud" {
		t.Fatalf("info = %+v, want agentgateway/deepseek-v4-flash:0731-cloud", info)
	}
	if info.Ollama {
		t.Fatalf("info = %+v, expected Ollama to be false (the -cloud tag must not route to Ollama)", info)
	}
}

func TestResolveAgentGatewayCaseInsensitive(t *testing.T) {
	info, err := Resolve("AGENTGATEWAY/deepseek-v4-flash:0731-cloud")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Provider != "agentgateway" || info.Model != "deepseek-v4-flash:0731-cloud" {
		t.Fatalf("info = %+v, want agentgateway/deepseek-v4-flash:0731-cloud", info)
	}
}

func TestContextWindowSizeForAgentGateway(t *testing.T) {
	if got := ContextWindowSizeFor("agentgateway", "deepseek-v4-flash:0731-cloud"); got != 1_048_576 {
		t.Errorf("ContextWindowSizeFor(agentgateway, deepseek-v4-flash:0731-cloud) = %d, want 1048576", got)
	}
}

// TestContextWindowSizeForAgentGatewayLayeredRoutes pins that agentgateway/
// prefix and downstream provider prefixes (gemini/, anthropic/, openai/) are
// stripped in sequence so layered names resolve to the underlying vendor's
// nominal window instead of falling back to 0 (which triggers 256k default).
func TestContextWindowSizeForAgentGatewayLayeredRoutes(t *testing.T) {
	tests := []struct {
		model string
		want  int64
	}{
		{"gemini/gemini-2.5-flash", 1_048_576},
		{"gemini/gemini-3.8-flash", 1_048_576},
		{"gemini-3.8-flash", 1_048_576},
		{"agentgateway/gemini/gemini-2.5-flash", 1_048_576},
		{"agentgateway/gemini/gemini-3.8-flash", 1_048_576},
		{"agentgateway/gemini-3.8-flash", 1_048_576},
		{"agentgateway/anthropic/claude-3-5-sonnet", 200_000},
		{"anthropic/claude-3-5-sonnet", 200_000},
		{"agentgateway/openai/gpt-5.2", 1_050_000},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := ContextWindowSizeFor("agentgateway", tt.model); got != tt.want {
				t.Errorf("ContextWindowSizeFor(agentgateway, %q) = %d, want %d", tt.model, got, tt.want)
			}
			if got := ContextWindowSize(tt.model); got != tt.want {
				t.Errorf("ContextWindowSize(%q) = %d, want %d", tt.model, got, tt.want)
			}
		})
	}
}

// TestContextWindowSizeForAgentGatewayVirtualModels pins that the gateway's
// virtual model names resolve to the deepseek window they route to. A session
// that names the virtual model (e.g. `ollama-deepseek`) must not fall back to a
// 0 window, which disables auto-compaction and lets the session grow unchecked
// until the model hits its output cap.
func TestContextWindowSizeForAgentGatewayVirtualModels(t *testing.T) {
	for _, name := range []string{"ollama-deepseek", "ollama-deepseek-balanced", "ollama-dsf4", "pi-fast"} {
		if got := ContextWindowSizeFor("agentgateway", name); got != 1_000_000 {
			t.Errorf("ContextWindowSizeFor(agentgateway, %q) = %d, want 1000000", name, got)
		}
	}
}

// TestListAgentGatewayModels covers the listing path against a stub gateway:
// the OpenAI {"data":[...]} envelope, and the bearer header a gateway that
// requires the optional AGENTGATEWAY_API_KEY would check.
func TestListAgentGatewayModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q, want /v1/models", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer agw-key" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer agw-key")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "agentgateway", "owned_by": "openai"},
				{"id": "ollama1/*", "owned_by": "openai"},
			},
		})
	}))
	defer srv.Close()

	models, err := listAgentGatewayModels(context.Background(), ListModelsOptions{
		APIKey:  "agw-key",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("listAgentGatewayModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("got %d models, want 2", len(models))
	}
	if models[0].ID != "agentgateway" {
		t.Errorf("models[0].ID = %q, want agentgateway", models[0].ID)
	}
	// A wildcard route is a real gateway entry and must survive listing.
	if models[1].ID != "ollama1/*" {
		t.Errorf("models[1].ID = %q, want ollama1/*", models[1].ID)
	}
}

// TestListAgentGatewayModelsKeepsServedContextWindow pins that the listing
// trusts the window the gateway reports instead of overwriting it from the
// embedded table. The two disagree here on purpose: a local lookup for
// gpt-5.6-luna returns 272000 (a pricing-tier boundary that was mistaken for a
// context window), while the gateway reports the real ceilings. If the
// backfill is ever reintroduced this test fails on the first assertion.
func TestListAgentGatewayModelsKeepsServedContextWindow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":               "gpt-5.6-luna",
					"object":           "model",
					"owned_by":         "openai",
					"name":             "GPT-5.6 Luna",
					"context_window":   1050000,
					"context_length":   1050000,
					"max_input_tokens": 922000,
					"max_tokens":       128000,
				},
			},
		})
	}))
	defer srv.Close()

	models, err := listAgentGatewayModels(context.Background(), ListModelsOptions{
		APIKey:  "agw-key",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("listAgentGatewayModels: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("got %d models, want 1", len(models))
	}
	m := models[0]
	if m.ContextWindow != 1_050_000 {
		t.Errorf("ContextWindow = %d, want 1050000 (served), not the local table's 272000", m.ContextWindow)
	}
	if m.MaxInputTokens != 922_000 {
		t.Errorf("MaxInputTokens = %d, want 922000", m.MaxInputTokens)
	}
	if m.MaxTokens != 128_000 {
		t.Errorf("MaxTokens = %d, want 128000", m.MaxTokens)
	}
	if m.DisplayName != "GPT-5.6 Luna" {
		t.Errorf("DisplayName = %q, want %q", m.DisplayName, "GPT-5.6 Luna")
	}
}

// TestListAgentGatewayModelsVirtualModelStaysZero pins the deliberate-absence
// case. The gateway describes a virtual model with owned_by "virtual" and no
// limits, because it intersects its targets and will not advertise a limit that
// fails for one of them. pi-fast has a 1000000 entry in context-windows.json;
// substituting it would be exactly the guess the gateway refused to make.
func TestListAgentGatewayModelsVirtualModelStaysZero(t *testing.T) {
	// Guard the premise: if the table stops carrying pi-fast this test no
	// longer proves anything, because there would be nothing to wrongly
	// substitute.
	if table := ContextWindowSizeFor("agentgateway", "pi-fast"); table == 0 {
		t.Skip("pi-fast is no longer in the context-window table; nothing to substitute")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "pi-fast", "object": "model", "owned_by": "virtual"},
			},
		})
	}))
	defer srv.Close()

	models, err := listAgentGatewayModels(context.Background(), ListModelsOptions{
		APIKey:  "agw-key",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("listAgentGatewayModels: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("got %d models, want 1", len(models))
	}
	if got := models[0].ContextWindow; got != 0 {
		t.Errorf("ContextWindow = %d, want 0: the gateway reported no limit for this virtual model", got)
	}
	if got := models[0].OwnedBy; got != "virtual" {
		t.Errorf("OwnedBy = %q, want %q", got, "virtual")
	}
}

// TestListAgentGatewayModelsCapabilities pins the structured flags, including
// the distinction between a flag the gateway omitted (unknown) and one it set
// to false.
func TestListAgentGatewayModelsCapabilities(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":       "claude-opus-5",
					"owned_by": "anthropic",
					"capabilities": map[string]any{
						"reasoning":          true,
						"structured_outputs": true,
						"tools":              true,
						"temperature":        false,
					},
				},
				{
					"id":       "some-unknown-model",
					"owned_by": "custom",
					// No capabilities block at all.
				},
			},
		})
	}))
	defer srv.Close()

	models, err := listAgentGatewayModels(context.Background(), ListModelsOptions{
		APIKey:  "agw-key",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("listAgentGatewayModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("got %d models, want 2", len(models))
	}

	known := models[0]
	if known.Reasoning == nil || !*known.Reasoning {
		t.Errorf("Reasoning = %v, want true", known.Reasoning)
	}
	if known.Temperature == nil || *known.Temperature {
		t.Errorf("Temperature = %v, want false", known.Temperature)
	}

	// An omitted block is unknown, not false.
	unknown := models[1]
	if unknown.Reasoning != nil {
		t.Errorf("Reasoning = %v, want nil (gateway said nothing)", *unknown.Reasoning)
	}
	if unknown.ToolCall != nil {
		t.Errorf("ToolCall = %v, want nil", *unknown.ToolCall)
	}
}

// TestListModelsRoutesAgentGateway pins that the exported entry point reaches
// the agentgateway branch, not the default "unsupported provider" error.
func TestListModelsRoutesAgentGateway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": "agentgateway", "owned_by": "openai"}},
		})
	}))
	defer srv.Close()

	models, err := ListModels(context.Background(), "agentgateway", ListModelsOptions{BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("ListModels(agentgateway): %v", err)
	}
	if len(models) != 1 || models[0].ID != "agentgateway" {
		t.Fatalf("models = %+v, want one entry with ID agentgateway", models)
	}
}

// TestNewAgentGatewayWrapsConstructionError pins that a construction failure
// names agentgateway rather than the OpenAI client it delegates to: a missing
// CA bundle is the realistic trigger, via --ca-cert.
func TestNewAgentGatewayWrapsConstructionError(t *testing.T) {
	_, err := NewAgentGateway(context.Background(), "agentgateway", "", "", &LLMOptions{
		CACertPath: filepath.Join(t.TempDir(), "absent.pem"),
	})
	if err == nil {
		t.Fatal("NewAgentGateway: want an error for an unreadable CA bundle")
	}
	if !strings.Contains(err.Error(), "creating agentgateway client") {
		t.Errorf("error = %q, want it to name agentgateway", err)
	}
}

// TestContextWindowSizeForAgentGatewayCloudModels pins the context windows of
// the Ollama cloud models agentgateway routes. Each window is looked up by the
// form pi-go actually resolves to — the ollama1/ prefix is stripped, leaving
// the :cloud-tagged model name.
//
// The numbers are Ollama's own, not models.dev's: Ollama enforces the limit it
// reports, and the two sources disagree for glm-5.2 and glm-5.3-flash. A
// window that is too small makes the session compact before the model would
// have refused the prompt; one that is too large leaves the session growing
// until the API rejects it. Both are real failures, so the value has to be
// the one the server enforces.
func TestContextWindowSizeForAgentGatewayCloudModels(t *testing.T) {
	tests := map[string]int64{
		"deepseek-v4-flash:0731-cloud": 1_048_576,
		"deepseek-v4-pro:0813-cloud":   1_048_576,
		"gemma4:cloud":                 262_144,
		"glm-5.1:cloud":                202_752,
		"glm-5.2:cloud":                1_048_576,
		"glm-5.3:cloud":                1_048_576,
		"glm-5.3-flash:cloud":          1_048_576,
		"minimax-m3.1-flash:cloud":     1_000_000,
		"minimax-m3:cloud":             512_000,
		"gpt-oss:120b-cloud":           131_072,
		"kimi-k3:cloud":                1_048_576,
	}
	for model, want := range tests {
		t.Run(model, func(t *testing.T) {
			for _, prefixed := range []string{
				model,
				"ollama1/" + model,
				"ollama/" + model,
			} {
				if got := ContextWindowSizeFor("agentgateway", prefixed); got != want {
					t.Errorf("ContextWindowSizeFor(agentgateway, %q) = %d, want %d", prefixed, got, want)
				}
			}
		})
	}
}

// TestGatewayRoutesToGemini pins the route-to-protocol decision that picks the
// native Gemini client.
//
// The failure this guards is not a crash, it is a quiet wrong answer: an
// OpenAI-shaped request through a native Gemini route has its
// {"type":"google_search"} tool dropped in conversion, and the model then
// answers from its own priors with full confidence. Nothing in the response
// says the tool went missing, so the only defense is routing correctly here.
func TestGatewayRoutesToGemini(t *testing.T) {
	tests := []struct {
		name  string
		model string
		want  bool
	}{
		{name: "layered gemini route", model: "gemini/gemini-2.5-flash", want: true},
		{name: "bare gemini id", model: "gemini-2.5-flash", want: true},
		{name: "case and space tolerated", model: "  GEMINI-2.5-Flash ", want: true},
		{name: "ollama route is not gemini", model: "ollama/qwen3.5:4b-mlx", want: false},
		{name: "openai route is not gemini", model: "gpt-5.6-luna", want: false},
		{name: "a gemini-looking name inside another route is not gemini", model: "openai/gemini-x", want: false},
		{name: "empty", model: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GatewayRoutesToGemini(tt.model); got != tt.want {
				t.Errorf("GatewayRoutesToGemini(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

// TestNewAgentGatewayGeminiRoute pins that a gateway Gemini model gets the
// native client, not the OpenAI one, and that the gateway credential survives
// on the request.
//
// The Authorization assertion is the load-bearing one. The gateway's API-key
// policy reads Authorization: Bearer, and the genai SDK never sets that header
// — so without the injection every call to a gateway with a policy 401s. That
// failure names the gateway, not this code, which is what makes it worth
// pinning rather than discovering in production.
func TestNewAgentGatewayGeminiRoute(t *testing.T) {
	t.Run("native client is chosen and carries the gateway key", func(t *testing.T) {
		opts := &LLMOptions{}
		llm, err := NewAgentGateway(context.Background(), "gemini/gemini-2.5-flash", "gw-key", "", opts)
		if err != nil {
			t.Fatalf("NewAgentGateway error: %v", err)
		}
		if _, ok := llm.(*openaiModel); ok {
			t.Error("got *openaiModel, want the native Gemini client for a gemini route")
		}
		if llm.Name() != "gemini/gemini-2.5-flash" {
			t.Errorf("Name() = %q, want the name passed through unchanged", llm.Name())
		}
		if got := opts.ExtraHeaders["Authorization"]; got != "Bearer gw-key" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer gw-key")
		}
	})

	t.Run("a nil ExtraHeaders map is initialized rather than panicking", func(t *testing.T) {
		opts := &LLMOptions{}
		if _, err := NewAgentGateway(context.Background(), "gemini-2.5-flash", "gw-key", "", opts); err != nil {
			t.Fatalf("NewAgentGateway error: %v", err)
		}
		if opts.ExtraHeaders == nil {
			t.Fatal("ExtraHeaders is nil; writing to it would panic on the next call")
		}
	})

	t.Run("no key means no Authorization header", func(t *testing.T) {
		t.Setenv("AGENTGATEWAY_API_KEY", "")
		opts := &LLMOptions{}
		if _, err := NewAgentGateway(context.Background(), "gemini-2.5-flash", "", "", opts); err != nil {
			t.Fatalf("NewAgentGateway error: %v", err)
		}
		if _, ok := opts.ExtraHeaders["Authorization"]; ok {
			t.Error("Authorization set without a key; an empty bearer is worse than none")
		}
	})

	t.Run("an ollama route still takes the OpenAI client", func(t *testing.T) {
		llm, err := NewAgentGateway(context.Background(), "ollama/qwen3.5:4b-mlx", "", "", nil)
		if err != nil {
			t.Fatalf("NewAgentGateway error: %v", err)
		}
		if _, ok := llm.(*openaiModel); !ok {
			t.Errorf("expected *openaiModel for an ollama route, got %T", llm)
		}
	})
}

// TestAgentGatewayGeminiLayeredNameEscapesTheWirePath is the regression test for
// a layered gateway Gemini route answering 404.
//
// A gateway route named gemini/<id> — the shape its own pi-fast failover uses —
// reaches the native client as "gemini/<id>". The genai SDK pastes the model
// into the URL path without escaping, so the slash split the request into an
// extra segment: /v1beta/models/gemini/gemini-4-neon:generateContent. The
// gateway has no route for that and answered 404 with an empty body — no
// message, no model name, nothing pointing at the slash.
//
// The assertion is on r.URL.EscapedPath() rather than r.URL.Path because the
// distinction IS the bug: Go's URL keeps the raw %2F in RawPath while Path
// decodes it back to "/", so a test reading Path cannot tell the two requests
// apart.
func TestAgentGatewayGeminiLayeredNameEscapesTheWirePath(t *testing.T) {
	var gotPath string
	var gotEscapedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotEscapedPath = r.URL.EscapedPath()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{{
				"content": map[string]any{
					"role":  "model",
					"parts": []map[string]any{{"text": "hi"}},
				},
			}},
		})
	}))
	defer srv.Close()

	llm, err := NewAgentGateway(context.Background(), "gemini/gemini-4-neon", "gw-key", srv.URL, &LLMOptions{})
	if err != nil {
		t.Fatalf("NewAgentGateway error: %v", err)
	}

	req := &model.LLMRequest{Contents: []*genai.Content{
		{Role: "user", Parts: []*genai.Part{{Text: "hello"}}},
	}}
	for resp, err := range llm.GenerateContent(context.Background(), req, false) {
		if err != nil {
			t.Fatalf("GenerateContent error: %v", err)
		}
		_ = resp
	}

	const want = "/v1beta/models/gemini%2Fgemini-4-neon:generateContent"
	if gotEscapedPath != want {
		t.Errorf("request path = %q, want %q: an unescaped slash makes the model a\n"+
			"second path segment, which the gateway answers with an empty 404", gotEscapedPath, want)
	}
	if gotPath != "/v1beta/models/gemini/gemini-4-neon:generateContent" {
		t.Errorf("decoded path = %q, want the %s decoded back to a slash", gotPath, "%2F")
	}

	// The user-facing name must stay exactly what was asked for: it labels the
	// session and the TUI, and %2F there would be a second bug.
	if llm.Name() != "gemini/gemini-4-neon" {
		t.Errorf("Name() = %q, want the requested name unchanged", llm.Name())
	}
}

// TestAgentGatewayGeminiUnlayeredNameIsUnchanged pins the no-op half: a bare
// gemini-<id> route has no slash to escape, and must not be rewritten into
// something the gateway cannot resolve. Without this, a fix that escaped every
// name — or escaped the colon out of gemma4:e4b — would look correct above.
func TestAgentGatewayGeminiUnlayeredNameIsUnchanged(t *testing.T) {
	for _, name := range []string{"gemini-4-neon", "gemini-2.5-flash", "gemini-3.8-flash"} {
		if got := geminiWireName(name); got != name {
			t.Errorf("geminiWireName(%q) = %q, want it unchanged", name, got)
		}
	}
}

func TestGeminiWireName(t *testing.T) {
	tests := []struct {
		name  string
		model string
		want  string
	}{
		{name: "layered route escapes the slash", model: "gemini/gemini-4-neon", want: "gemini%2Fgemini-4-neon"},
		{name: "unlayered id is untouched", model: "gemini-4-neon", want: "gemini-4-neon"},
		{name: "a colon in the id survives", model: "gemma4:e4b", want: "gemma4:e4b"},
		{name: "a query separator cannot start a query", model: "gemini/x?alt=json", want: "gemini%2Fx%3Falt=json"},
		{name: "a fragment separator is escaped too", model: "gemini/x#y", want: "gemini%2Fx%23y"},
		{name: "surrounding space is dropped", model: " gemini/gemini-4-neon ", want: "gemini%2Fgemini-4-neon"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := geminiWireName(tt.model); got != tt.want {
				t.Errorf("geminiWireName(%q) = %q, want %q", tt.model, got, tt.want)
			}
		})
	}
}

// TestAgentGatewayGeminiWireNameHonorsRequestOverride pins that the escape
// applies to the model the request is actually for, not the one the client was
// built with.
//
// A BeforeModelCallback may set req.Model to retarget a single call, and the
// genai SDK honors that override. An earlier version of the escaping wrapper
// wrote the configured name unconditionally, which silently sent an overridden
// request to the wrong model — a worse failure than the 404 it fixed, because
// the answer would come back from a model nobody asked for.
func TestAgentGatewayGeminiWireNameHonorsRequestOverride(t *testing.T) {
	tests := []struct {
		name         string
		gatewayModel string
		reqModel     string
		want         string
	}{
		{
			name:         "layered gateway route, bare override drops the escape",
			gatewayModel: "gemini/gemini-4-neon",
			reqModel:     "gemini-3.8-flash",
			want:         "/v1beta/models/gemini-3.8-flash:generateContent",
		},
		{
			name:         "bare gateway route, layered override gains the escape",
			gatewayModel: "gemini-4-neon",
			reqModel:     "gemini/gemini-3.8-flash",
			want:         "/v1beta/models/gemini%2Fgemini-3.8-flash:generateContent",
		},
		{
			name:         "an empty override falls back to the configured name",
			gatewayModel: "gemini/gemini-4-neon",
			reqModel:     "",
			want:         "/v1beta/models/gemini%2Fgemini-4-neon:generateContent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.EscapedPath()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"role":  "model",
							"parts": []map[string]any{{"text": "hi"}},
						},
					}},
				})
			}))
			defer srv.Close()

			llm, err := NewAgentGateway(context.Background(), tt.gatewayModel, "gw-key", srv.URL, &LLMOptions{})
			if err != nil {
				t.Fatalf("NewAgentGateway error: %v", err)
			}
			req := &model.LLMRequest{
				Model:    tt.reqModel,
				Contents: []*genai.Content{{Role: "user", Parts: []*genai.Part{{Text: "hello"}}}},
			}
			for _, err := range llm.GenerateContent(context.Background(), req, false) {
				if err != nil {
					t.Fatalf("GenerateContent error: %v", err)
				}
			}
			if got != tt.want {
				t.Errorf("path = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestAgentGatewayMistralThinkingChunksInContent pins the bug the traces showed:
// a gateway route serving a Mistral upstream returns reasoning inside `content`
// as a typed chunk array, and openai-go leaves that array's raw JSON in its
// string field, so without a decoder the transcript shows `[{...}][{...}]…`
// instead of the answer.
//
// The route name is deliberately NOT mistral-shaped. agentgateway's own golden
// fixture for this wire shape is a model called zai-glm-5-3, so a decoder gated
// on the model name misses exactly the case that was observed. The decoder is
// gated on the response shape instead.
func TestAgentGatewayMistralThinkingChunksInContent(t *testing.T) {
	modelNames := []string{"mistral/mistral-5-flash", "mistral-5-flash", "zai-glm-5-3"}
	for _, modelName := range modelNames {
		t.Run(modelName, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				chunks := []string{
					`{"id":"s1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"first "}]}]}}]}`,
					`{"id":"s1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"second"}]},{"type":"text","text":"Hello"}]}}]}`,
					`{"id":"s1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":" world"}}]}`,
					`{"id":"s1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
				}
				for _, chunk := range chunks {
					_, _ = w.Write([]byte("data: " + chunk + "\n\n"))
				}
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			defer srv.Close()

			llm, err := NewAgentGateway(context.Background(), modelName, "gw-key", srv.URL, &LLMOptions{})
			if err != nil {
				t.Fatalf("NewAgentGateway error: %v", err)
			}
			req := &model.LLMRequest{Contents: []*genai.Content{{Role: "user", Parts: []*genai.Part{{Text: "hi"}}}}}
			var thinking, answer strings.Builder
			var last *model.LLMResponse
			for resp, err := range llm.GenerateContent(context.Background(), req, true) {
				if err != nil {
					t.Fatalf("GenerateContent error: %v", err)
				}
				last = resp
				if !resp.Partial || resp.Content == nil {
					continue
				}
				for _, part := range resp.Content.Parts {
					if part == nil {
						continue
					}
					if resp.Content.Role == "thinking" {
						thinking.WriteString(part.Text)
					} else {
						answer.WriteString(part.Text)
					}
				}
			}

			if thinking.String() != "first second" {
				t.Errorf("streamed thinking = %q, want %q", thinking.String(), "first second")
			}
			if answer.String() != "Hello world" {
				t.Errorf("streamed answer = %q, want %q", answer.String(), "Hello world")
			}
			if strings.Contains(answer.String(), `"type":"thinking"`) {
				t.Errorf("raw thinking JSON leaked into the answer: %q", answer.String())
			}
			if last == nil || !last.TurnComplete {
				t.Fatal("expected a final TurnComplete response")
			}
			if len(last.Content.Parts) == 0 || last.Content.Parts[0].Text != "Hello world" {
				t.Errorf("final content = %+v, want the answer text intact", last.Content.Parts)
			}
		})
	}
}

// TestAgentGatewayMistralThinkingChunksNonStreaming is the non-streaming half:
// the whole chunk array arrives in one message.content string.
func TestAgentGatewayMistralThinkingChunksNonStreaming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"zai-glm-5-3",` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":` + mistralThinkChunk +
			`},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`))
	}))
	defer srv.Close()

	llm, err := NewAgentGateway(context.Background(), "zai-glm-5-3", "gw-key", srv.URL, &LLMOptions{})
	if err != nil {
		t.Fatalf("NewAgentGateway error: %v", err)
	}
	req := &model.LLMRequest{Contents: []*genai.Content{{Role: "user", Parts: []*genai.Part{{Text: "hi"}}}}}
	var responses []*model.LLMResponse
	for resp, err := range llm.GenerateContent(context.Background(), req, false) {
		if err != nil {
			t.Fatalf("GenerateContent error: %v", err)
		}
		responses = append(responses, resp)
	}
	if len(responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(responses))
	}
	parts := responses[0].Content.Parts
	if len(parts) != 2 {
		t.Fatalf("expected thinking and answer parts, got %d: %+v", len(parts), parts)
	}
	if parts[0].Text != "step one step two" {
		t.Errorf("thinking part = %q, want %q", parts[0].Text, "step one step two")
	}
	if parts[1].Text != "the answer" {
		t.Errorf("answer part = %q, want %q", parts[1].Text, "the answer")
	}
}
