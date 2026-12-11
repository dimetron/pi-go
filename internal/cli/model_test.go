package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/dimetron/pi-go/internal/provider"
	"github.com/dimetron/pi-go/internal/testenv"
)

// runModelList executes the cobra "model list" command with the given args,
// capturing stdout. It returns the stdout output and any execution error.
func runModelListCapture(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCmd()
	cmd.SetArgs(append([]string{"model", "list"}, args...))
	var execErr error
	stdout := captureStdout(t, func() {
		execErr = cmd.Execute()
	})
	return stdout, execErr
}

// isolateRunModelListEnv clears machine-wide credentials that could leak into
// runModelList via loadDotEnv or config lookups, then chdirs into a clean
// temp dir so findNearestDotEnv can't find any .pi-go/.env file.
// It registers a cleanup to restore the previous working directory.
//
// Callers that need specific credentials should set them AFTER calling this
// helper, so those values are not wiped.
func isolateRunModelListEnv(t *testing.T) {
	t.Helper()
	testenv.SetHome(t, t.TempDir())
	// Clear system-level credentials that may leak through loadDotEnv or
	// config.APIKeys/BaseURLs lookups. Do NOT clear vars the caller may have
	// already set; we clear here only the unprefixed "real machine" sources
	// that we know about.
	//
	// Every entry in allProviders needs its key and base-URL vars listed here.
	// The no-args path queries any provider with either one set, so a var left
	// out sends a live request to that vendor from a unit test — which then
	// fails, or passes, depending on whose machine it runs on. loadDotEnv uses
	// os.Setenv, so a value picked up from .pi-go/.env by an earlier
	// non-isolated test outlives that test and reaches this one.
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
		"GEMINI_API_KEY", "GOOGLE_API_KEY",
		"MISTRAL_API_KEY",
		"XAI_API_KEY",
		"AZURE_OPENAI_API_KEY", "AZUREOPENAI_API_KEY", "AZURE_API_KEY",
		"ANTHROPIC_BASE_URL", "GEMINI_BASE_URL", "MISTRAL_BASE_URL",
		"XAI_BASE_URL",
		"OLLAMA_HOST",
		"OPENAI_API_KEY", "OPENAI_BASE_URL",
		"OPENROUTER_API_KEY", "OPENROUTER_BASE_URL",
		"AGENTGATEWAY_API_KEY", "AGENTGATEWAY_BASE_URL",
	} {
		t.Setenv(k, "")
	}
	prevDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	cleanDir := t.TempDir()
	if err := os.Chdir(cleanDir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(prevDir) })
	flagURL = ""
	flagInsecure = false
}
func TestRunModelList_OpenAI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "gpt-5.5", "owned_by": "openai"},
				{"id": "gpt-4o", "owned_by": "openai"},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "openai", "--url", srv.URL)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "gpt-5.5") {
		t.Errorf("output missing gpt-5.5: %s", out)
	}
	if !strings.Contains(out, "openai (2 models)") {
		t.Errorf("expected 2 models header: %s", out)
	}
}

func TestRunModelList_Anthropic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "claude-sonnet-5", "type": "model"},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "anthropic", "--url", srv.URL)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "claude-sonnet-5") {
		t.Errorf("output missing claude-sonnet-5: %s", out)
	}
}

func TestRunModelList_OpenRouter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "google/gemini-3.7-flash", "owned_by": "openrouter"},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "openrouter", "--url", srv.URL)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "google/gemini-3.7-flash") {
		t.Errorf("output missing google/gemini-3.7-flash: %s", out)
	}
}

func TestRunModelList_Mistral(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":                 "mistral-large-latest",
					"owned_by":           "mistral",
					"max_context_length": 128000,
					"capabilities": map[string]any{
						"completion_chat": true,
						"vision":          true,
					},
				},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "mistral", "--url", srv.URL)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "mistral-large-latest") {
		t.Errorf("output missing mistral-large-latest: %s", out)
	}
	if !strings.Contains(out, "128K") {
		t.Errorf("output missing context window 128K: %s", out)
	}
	// The listing renders capabilities into a markdown table cell, so they
	// are joined with ", " rather than packed together.
	if !strings.Contains(out, "completion_chat, vision") {
		t.Errorf("output missing capabilities: %s", out)
	}
}

func TestRunModelList_MistralJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":                 "mistral-large-latest",
					"owned_by":           "mistral",
					"max_context_length": 128000,
					"capabilities": map[string]any{
						"completion_chat": true,
						"vision":          true,
					},
				},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "mistral", "--url", srv.URL, "-o", "json")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var doc struct {
		Provider  string `json:"provider"`
		FetchedAt string `json:"fetched_at"`
		Models    []struct {
			ID            string   `json:"id"`
			ContextWindow int64    `json:"context_window"`
			Capabilities  []string `json:"capabilities"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("output is not a JSON document: %v\n%s", err, out)
	}
	if doc.Provider != "mistral" {
		t.Errorf("provider = %q, want mistral", doc.Provider)
	}
	if doc.FetchedAt == "" {
		t.Error("fetched_at is empty")
	}
	if len(doc.Models) != 1 || doc.Models[0].ID != "mistral-large-latest" {
		t.Fatalf("models = %+v", doc.Models)
	}
	if doc.Models[0].ContextWindow != 128000 {
		t.Errorf("context_window = %d, want 128000", doc.Models[0].ContextWindow)
	}
	if len(doc.Models[0].Capabilities) != 2 {
		t.Errorf("capabilities = %v, want 2 entries", doc.Models[0].Capabilities)
	}
}

// TestRunModelList_JSONSortsByID pins the ordering guarantee the checked-in
// modeldata/ snapshots rely on: `make fetch-models` writes this output straight
// to disk, so an API that returns models in call order would otherwise produce
// a fresh diff on every fetch.
func TestRunModelList_JSONSortsByID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "mistral-small-latest", "capabilities": map[string]any{"completion_chat": true}},
				{"id": "codestral-latest", "capabilities": map[string]any{"completion_chat": true}},
				{"id": "mistral-large-latest", "capabilities": map[string]any{"completion_chat": true}},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "mistral", "--url", srv.URL, "-o", "json")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var doc struct {
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("output is not a JSON document: %v\n%s", err, out)
	}
	got := make([]string, len(doc.Models))
	for i, m := range doc.Models {
		got[i] = m.ID
	}
	want := []string{"codestral-latest", "mistral-large-latest", "mistral-small-latest"}
	if !slices.Equal(got, want) {
		t.Errorf("model order = %v, want %v", got, want)
	}
}

func TestRunModelList_Gemini(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{
				{"name": "models/gemini-3.5-flash", "displayName": "Gemini 3.5 Flash"},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "gemini", "--url", srv.URL)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "gemini-3.5-flash") {
		t.Errorf("output missing gemini-3.5-flash: %s", out)
	}
}

// Azure lists from the embedded catalog and issues no request at all: there is
// no key-authenticated route that enumerates deployments. The stub server is
// here to prove it stays untouched even when --url points at one.
func TestRunModelList_Azure(t *testing.T) {
	isolateRunModelListEnv(t)
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{}})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "azure", "--url", srv.URL)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if hits != 0 {
		t.Errorf("made %d requests, want 0 — the azure catalog is embedded", hits)
	}
	for _, want := range []string{
		"deployments, from the embedded catalog",
		"gpt-5.6-luna",
		"1.05M context",
		"--model azure/<deployment>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// A user with only Azure configured previously got "no providers configured",
// because azure is absent from allProviders.
func TestRunModelList_NoArgs_AzureOnly(t *testing.T) {
	// The no-args path always queries ollama, so it needs a stub to reach —
	// otherwise the run fails on ollama and never says anything about azure.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{}})
	}))
	defer srv.Close()
	isolateRunModelListEnv(t)
	t.Setenv("AZUREOPENAI_API_KEY", "testkey")
	t.Setenv("OLLAMA_HOST", srv.URL)

	out, err := runModelListCapture(t)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "gpt-5.6-luna") {
		t.Errorf("no-args listing omitted the azure catalog:\n%s", out)
	}
}

func TestHumanTokens(t *testing.T) {
	cases := map[int64]string{
		1_050_000: "1.05M",
		1_000_000: "1.00M",
		272_000:   "272K",
		8_000:     "8K",
		32_768:    "32K",
		512:       "512",
	}
	for n, want := range cases {
		if got := humanTokens(n); got != want {
			t.Errorf("humanTokens(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestPriceAmount(t *testing.T) {
	cases := map[float64]string{
		0:     "—",
		2.5:   "2.50",
		10:    "10.00",
		0.5:   "0.50",
		0.075: "0.07",
		0.005: "0.005",
		1.25:  "1.25",
	}
	for v, want := range cases {
		if got := priceAmount(v); got != want {
			t.Errorf("priceAmount(%v) = %q, want %q", v, got, want)
		}
	}
}

func TestEnrichAndFilterModels(t *testing.T) {
	// gpt-image-2 is deprecated, released 2026-04-21, unpriced — filtered.
	// gpt-5.5 is priced and current — kept, with its release date annotated.
	// gpt-image-2 replaced gpt-image-1-mini as this fixture when the 2026-12-11
	// models.dev snapshot dropped that model from its openai list.
	in := []provider.ModelInfo{
		{ID: "gpt-image-2"},
		{ID: "gpt-5.5"},
	}
	out := enrichAndFilterModels("openai", in)
	if len(out) != 1 || out[0].ID != "gpt-5.5" {
		t.Fatalf("enrichAndFilterModels = %+v, want only gpt-5.5", out)
	}
	if out[0].ReleaseDate != "2026-04-23" {
		t.Errorf("gpt-5.5 release date = %q, want 2026-04-23", out[0].ReleaseDate)
	}
}

func TestEnrichAndFilterModelsNonText(t *testing.T) {
	// gpt-image-2 emits image output, not text — filtered even though it is
	// priced and current. gpt-4o emits text — kept.
	in := []provider.ModelInfo{
		{ID: "gpt-image-2"},
		{ID: "gpt-4o"},
	}
	out := enrichAndFilterModels("openai", in)
	if len(out) != 1 || out[0].ID != "gpt-4o" {
		t.Fatalf("enrichAndFilterModels = %+v, want only gpt-4o", out)
	}
}

func TestModelPrice(t *testing.T) {
	// Known model with pricing in the embedded snapshot.
	if got := modelPrice("openai", "gpt-5.5"); got != "$5.00/$30.00 per 1M" {
		t.Errorf("modelPrice(openai, gpt-5.5) = %q, want $5.00/$30.00 per 1M", got)
	}
	// Prefix match: dated model ID resolves against its base entry.
	if got := modelPrice("anthropic", "claude-opus-4-7-20260101"); got != "$5.00/$25.00 per 1M" {
		t.Errorf("modelPrice(anthropic, claude-opus-4-7-20260101) = %q, want $5.00/$25.00 per 1M", got)
	}
	// Unknown model shows no price.
	if got := modelPrice("openai", "definitely-not-a-model"); got != "" {
		t.Errorf("modelPrice(openai, definitely-not-a-model) = %q, want empty", got)
	}
	// Local provider (ollama) has no pricing.
	if got := modelPrice("ollama", "llama3:latest"); got != "" {
		t.Errorf("modelPrice(ollama, llama3:latest) = %q, want empty", got)
	}
}

// TestModelPriceOllamaCloud pins the ollama-cloud pricing path: a cloud-tagged
// model listed by the local daemon shows the api.ollama.com rate from the
// embedded ollama.com/pricing snapshot, matched on the tag-stripped base name.
//
// The examples are real Ollama Cloud models, so a pricing refresh that retires
// one takes its price with it and makes this test fail for a reason that has
// nothing to do with the lookup logic. TestOllamaCloudPriceExamplesStillPriced
// names that cause directly, so the two failures are not confused.
func TestModelPriceOllamaCloud(t *testing.T) {
	// Base entry, exact match.
	if got := modelPrice("ollama", "glm-5.3:cloud"); got != "$1.40/$4.40 per 1M" {
		t.Errorf("modelPrice(ollama, glm-5.3:cloud) = %q, want $1.40/$4.40 per 1M", got)
	}
	// Sized/dated-cloud tag: the suffix is stripped before the lookup.
	if got := modelPrice("ollama", "deepseek-v4-pro:0813-cloud"); got != "$0.66/$1.98 per 1M" {
		t.Errorf("modelPrice(ollama, deepseek-v4-pro:0813-cloud) = %q, want $0.66/$1.98 per 1M", got)
	}
	if got := modelPrice("ollama", "gemma4:31b-cloud"); got != "$0.14/$0.40 per 1M" {
		t.Errorf("modelPrice(ollama, gemma4:31b-cloud) = %q, want $0.14/$0.40 per 1M", got)
	}
	// A versioned model whose name contains a dot and a digit: the tag strip
	// has to leave "minimax-m3.1-flash" intact, and the price lookup has to
	// pick it over the shorter "minimax-m3" it shares a prefix with.
	if got := modelPrice("ollama", "minimax-m3.1-flash:cloud"); got != "$0.15/$0.60 per 1M" {
		t.Errorf("modelPrice(ollama, minimax-m3.1-flash:cloud) = %q, want $0.15/$0.60 per 1M", got)
	}
	// A cloud-tagged model absent from the snapshot shows no price.
	if got := modelPrice("ollama", "nonexistent-model:cloud"); got != "" {
		t.Errorf("modelPrice(ollama, nonexistent-model:cloud) = %q, want empty", got)
	}
}

// TestOllamaCloudPriceExamplesStillPriced guards what actually broke CI on main:
// the examples TestModelPriceOllamaCloud pins are real catalog entries, and a
// `make fetch-ollama-pricing` refresh that drops a retired model removes its
// price silently. Without this check the failure reads as a lookup bug, which
// sends whoever is on call looking in the wrong place. This one says which
// model went away and what to do.
func TestOllamaCloudPriceExamplesStillPriced(t *testing.T) {
	for _, base := range []string{"glm-5.3", "deepseek-v4-pro", "gemma4"} {
		if _, ok := provider.OllamaCloudCost(base); !ok {
			t.Errorf("pricing example %q is no longer in the embedded snapshot: "+
				"Ollama retired it or the refresh dropped it. Pick a model the page "+
				"still lists and update TestModelPriceOllamaCloud to match.", base)
		}
	}
}

func TestOllamaCloudPriceKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"glm-5.3:cloud", "glm-5.3"},
		{"deepseek-v4-pro:0813-cloud", "deepseek-v4-pro:0813"},
		{"gemma4:31b-cloud", "gemma4:31b"},
		{"mistral-large-3:675b-cloud", "mistral-large-3:675b"},
		{"minimax-m3.1-flash:cloud", "minimax-m3.1-flash"},
		{"qwen3.5:397b", "qwen3.5:397b"}, // no cloud tag: untouched
	}
	for _, tt := range cases {
		if got := ollamaCloudPriceKey(tt.in); got != tt.want {
			t.Errorf("ollamaCloudPriceKey(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestPrintAzureDeployments(t *testing.T) {
	var sb strings.Builder
	printAzureDeployments(&sb)
	out := sb.String()

	want := len(provider.AzureDeployments())
	if !strings.Contains(out, fmt.Sprintf("azure (%d deployments", want)) {
		t.Errorf("header does not report %d deployments:\n%s", want, out)
	}
	// The window is the whole point of showing this table — a deployment name
	// alone says nothing that --model does not already.
	if !strings.Contains(out, "gpt-4") || !strings.Contains(out, "context") {
		t.Errorf("output missing deployment rows:\n%s", out)
	}
}

func TestRunModelList_UnknownProvider(t *testing.T) {
	_, err := runModelListCapture(t, "nope")
	if err == nil {
		t.Fatal("expected error for unknown provider")
	}
}

func TestRunModelList_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "server error")
	}))
	defer srv.Close()

	_, err := runModelListCapture(t, "openai", "--url", srv.URL)
	if err == nil {
		t.Fatal("expected error from failed API")
	}
}

func TestRunModelList_Ollama(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{
				{"name": "llama3:latest"},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "ollama", "--url", srv.URL)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "llama3:latest") {
		t.Errorf("output missing llama3:latest: %s", out)
	}
}

// TestRunModelList_NoArgs_OllamaOnly verifies that without args, ollama is
// always queried (the short-circuit branch in the allProviders loop) and
// the localhost default URL is used (the baseURL == "" && p == "ollama" branch).
func TestRunModelList_NoArgs_OllamaOnly(t *testing.T) {
	isolateRunModelListEnv(t)
	// The shared --url flag is applied to ollama too, so a stub server is
	// sufficient to exercise the ollama-only no-args path.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{
				{"name": "stub-model"},
			},
		})
	}))
	defer srv.Close()

	out, err := runModelListCapture(t, "--url", srv.URL)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "stub-model") {
		t.Errorf("output missing stub-model from ollama: %s", out)
	}
	if !strings.Contains(out, "ollama (1 models)") {
		t.Errorf("expected ollama header in output: %s", out)
	}
}

// TestRunModelList_NoArgs_EnvBaseURL covers the env-derived base URL branch
// for the no-args case where --url is not set, and ensures non-ollama
// providers are added to the query list when their base URL is configured.
func TestRunModelList_NoArgs_EnvBaseURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Distinguish openai from ollama by request path so ollama's
		// localhost query doesn't accidentally satisfy the openai assertion.
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "gpt-5.5"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{}})
	}))
	defer srv.Close()
	isolateRunModelListEnv(t)
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	t.Setenv("OPENAI_API_KEY", "testkey")
	// Point ollama at the mock too so the no-args branch (which always
	// queries ollama) does not depend on a real ollama server.
	t.Setenv("OLLAMA_HOST", srv.URL)

	out, err := runModelListCapture(t)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "gpt-5.5") {
		t.Errorf("output missing gpt-5.5: %s", out)
	}
	if !strings.Contains(out, "openai (1 models)") {
		t.Errorf("expected openai header in output: %s", out)
	}
}

// TestRunModelList_OllamaUnavailableIgnored pins that a failing ollama query is
// skipped silently rather than surfacing as an error: ollama is a local daemon
// that is often simply not running, so `model list` must still succeed for the
// providers that are up.
func TestRunModelList_OllamaUnavailableIgnored(t *testing.T) {
	// A server that 500s for ollama's /api/tags but serves openai's /v1/models.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "gpt-5.5"}},
			})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "ollama down")
	}))
	defer srv.Close()
	isolateRunModelListEnv(t)
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	t.Setenv("OPENAI_API_KEY", "testkey")
	// Point ollama at the mock too so the no-args branch (which always queries
	// ollama) hits the failing endpoint.
	t.Setenv("OLLAMA_HOST", srv.URL)

	out, err := runModelListCapture(t)
	if err != nil {
		t.Fatalf("Execute: %v (ollama failure must not fail the command)", err)
	}
	if !strings.Contains(out, "gpt-5.5") {
		t.Errorf("output missing gpt-5.5: %s", out)
	}
	if strings.Contains(out, "ollama") {
		t.Errorf("output should not mention the unavailable ollama provider: %s", out)
	}
}
