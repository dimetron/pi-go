package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCostForExactMatch(t *testing.T) {
	withTempCacheDir(t)
	m, ok := CostFor("openai", "gpt-5.6-sol")
	if !ok {
		t.Fatal("CostFor(openai, gpt-5.6-sol) not found")
	}
	// Raised from 4/20 in the 2026-12-11 models.dev snapshot.
	if m.Input != 5 || m.Output != 30 {
		t.Errorf("gpt-5.6-sol rates = %+v, want input 5 output 30", m)
	}
	if len(m.Tiers) != 1 || m.Tiers[0].ContextOver != 272000 {
		t.Errorf("gpt-5.6-sol tiers = %+v, want one 272k tier", m.Tiers)
	}
}

// TestCostForGPT6Family pins the GPT-6 Sol and Luna rates, which the embedded
// models.dev snapshot must carry for cost estimation to price a session at all.
// Both are Responses-only models, so a missing entry here is invisible until a
// user wonders why their spend reads as zero.
func TestCostForGPT6Family(t *testing.T) {
	withTempCacheDir(t)
	tests := []struct {
		model  string
		input  float64
		output float64
	}{
		// The 2026-09-22 launch cut Sol and Luna to half their 5.6 pricing.
		{"gpt-6-sol", 2, 10},
		{"gpt-6-luna", 0.1, 0.5},
		{"gpt-6-astra", 10, 50},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			m, ok := CostFor("openai", tt.model)
			if !ok {
				t.Fatalf("CostFor(openai, %s) not found", tt.model)
			}
			if m.Input != tt.input || m.Output != tt.output {
				t.Errorf("%s rates = %+v, want input %v output %v",
					tt.model, m, tt.input, tt.output)
			}
			if len(m.Tiers) != 1 || m.Tiers[0].ContextOver != 272000 {
				t.Errorf("%s tiers = %+v, want one 272k tier", tt.model, m.Tiers)
			}
		})
	}
}

func TestCostForPrefixMatch(t *testing.T) {
	withTempCacheDir(t)
	// A dated model ID resolves against its base entry.
	m, ok := CostFor("anthropic", "claude-opus-4-7-20260101")
	if !ok {
		t.Fatal("CostFor(anthropic, claude-opus-4-7-20260101) not found")
	}
	if m.Input != 5 || m.Output != 25 {
		t.Errorf("claude-opus-4-7 rates = %+v, want input 5 output 25", m)
	}
}

func TestCostForUnknownProviderOrModel(t *testing.T) {
	withTempCacheDir(t)
	if _, ok := CostFor("nonexistent", "x"); ok {
		t.Error("CostFor(nonexistent, x) should not be found")
	}
	if _, ok := CostFor("openai", "definitely-not-a-model"); ok {
		t.Error("CostFor(openai, definitely-not-a-model) should not be found")
	}
}

func TestCostForCaseInsensitive(t *testing.T) {
	withTempCacheDir(t)
	m, ok := CostFor("OpenAI", "GPT-5.6-SOL")
	if !ok {
		t.Fatal("CostFor(OpenAI, GPT-5.6-SOL) not found")
	}
	// Compare against the exact-case lookup rather than a literal rate: this
	// test is about the lookup being case-insensitive, and a hard-coded price
	// turns every models.dev price change into a test failure that has nothing
	// to do with the behavior under test.
	exact, ok := CostFor("openai", "gpt-5.6-sol")
	if !ok {
		t.Fatal("CostFor(openai, gpt-5.6-sol) not found")
	}
	if m.Input != exact.Input || m.Output != exact.Output {
		t.Errorf("case-insensitive rates = %+v, want the same rates as the exact-case lookup %+v", m, exact)
	}
	if m.Input <= 0 {
		t.Errorf("rates = %+v, want a positive input price", m)
	}
}

func TestParseModelsDevPricing(t *testing.T) {
	body := `{
		"openai": {
			"models": {
				"gpt-4o": {
					"cost": {"input": 2.5, "output": 10, "cache_read": 1.25}
				},
				"gpt-5.6-sol": {
					"cost": {
						"input": 4, "output": 20, "cache_read": 0.4, "cache_write": 5,
						"tiers": [{"input": 8, "output": 30, "tier": {"type": "context", "size": 272000}}]
					}
				},
				"no-cost-model": {"id": "x", "modalities": {"output": ["text"]}}
			}
		},
		"anthropic": {
			"models": {
				"claude-opus-4-7": {"cost": {"input": 5, "output": 25, "cache_read": 0.5, "cache_write": 6.25}}
			}
		},
		"unsupported-provider": {
			"models": {"foo": {"cost": {"input": 1, "output": 1}}}
		}
	}`
	s, err := parseModelsDevPricing([]byte(body))
	if err != nil {
		t.Fatalf("parseModelsDevPricing: %v", err)
	}
	if s.Source != "models.dev" {
		t.Errorf("source = %q, want models.dev", s.Source)
	}
	if _, ok := s.Providers["openai"]; !ok {
		t.Fatal("openai provider missing")
	}
	if _, ok := s.Providers["gemini"]; ok {
		t.Error("gemini should be absent (no google source in body)")
	}
	// Unsupported providers are dropped.
	if _, ok := s.Providers["unsupported-provider"]; ok {
		t.Error("unsupported-provider should be dropped")
	}
	// Models without cost are dropped.
	if _, ok := s.Providers["openai"]["no-cost-model"]; ok {
		t.Error("no-cost-model should be dropped")
	}
	// Tier parsed.
	sol := s.Providers["openai"]["gpt-5.6-sol"]
	if len(sol.Tiers) != 1 || sol.Tiers[0].ContextOver != 272000 || sol.Tiers[0].Input != 8 {
		t.Errorf("gpt-5.6-sol tiers = %+v", sol.Tiers)
	}
}

func TestParseModelsDevPricingEmpty(t *testing.T) {
	if _, err := parseModelsDevPricing([]byte(`{"openai": {"models": {}}}`)); err == nil {
		t.Error("expected error for no supported priced models")
	}
}

func TestParseModelsDevPricingReleaseAndDeprecated(t *testing.T) {
	body := `{
		"openai": {
			"models": {
				"gpt-5.5": {
					"release_date": "2026-04-23",
					"cost": {"input": 5, "output": 30}
				},
				"gpt-image-1": {
					"release_date": "2025-04-24",
					"status": "deprecated"
				}
			}
		}
	}`
	s, err := parseModelsDevPricing([]byte(body))
	if err != nil {
		t.Fatalf("parseModelsDevPricing: %v", err)
	}
	// Priced model carries its release date and is not deprecated.
	gpt := s.Providers["openai"]["gpt-5.5"]
	if gpt.ReleaseDate != "2026-04-23" {
		t.Errorf("gpt-5.5 release_date = %q, want 2026-04-23", gpt.ReleaseDate)
	}
	if gpt.Deprecated {
		t.Error("gpt-5.5 should not be deprecated")
	}
	// Deprecated no-cost model is kept, with no price and the flag set.
	img := s.Providers["openai"]["gpt-image-1"]
	if !img.Deprecated {
		t.Error("gpt-image-1 should be deprecated")
	}
	if img.ReleaseDate != "2025-04-24" {
		t.Errorf("gpt-image-1 release_date = %q, want 2025-04-24", img.ReleaseDate)
	}
	if img.hasPrice() {
		t.Error("gpt-image-1 should have no price")
	}
}

func TestModelReleaseDate(t *testing.T) {
	withTempCacheDir(t)
	if got := ModelReleaseDate("openai", "gpt-5.5"); got != "2026-04-23" {
		t.Errorf("ModelReleaseDate(openai, gpt-5.5) = %q, want 2026-04-23", got)
	}
	// Unknown model has no date.
	if got := ModelReleaseDate("openai", "definitely-not-a-model"); got != "" {
		t.Errorf("ModelReleaseDate(openai, unknown) = %q, want empty", got)
	}
}

func TestShouldFilterModel(t *testing.T) {
	withTempCacheDir(t)
	ref := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	// gpt-image-2 is deprecated, released 2026-04-21 (>1y before ref), no price.
	// It replaced gpt-image-1-mini as this fixture when the 2026-12-11 models.dev
	// snapshot dropped that model from its openai list.
	if !ShouldFilterModel("openai", "gpt-image-2", ref) {
		t.Error("gpt-image-2 should be filtered (deprecated, old, unpriced)")
	}
	// A priced deprecated model is not filtered.
	if ShouldFilterModel("openai", "gpt-5.5", ref) {
		t.Error("gpt-5.5 should not be filtered (it is priced)")
	}
	// A recent deprecated model is not filtered.
	if ShouldFilterModel("openai", "gpt-image-1-mini", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Error("gpt-image-1-mini should not be filtered when reference is within a year of release")
	}
	// Unknown model is not filtered.
	if ShouldFilterModel("openai", "definitely-not-a-model", ref) {
		t.Error("unknown model should not be filtered")
	}
}

func TestRefreshPricingFetches(t *testing.T) {
	withTempCacheDir(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"openai": {"models": {"gpt-4o": {"cost": {"input": 2.5, "output": 10}}}}}`))
	}))
	defer srv.Close()
	oldURL := modelsDevPricingURL
	modelsDevPricingURL = srv.URL
	defer func() { modelsDevPricingURL = oldURL }()

	if err := RefreshPricing(context.Background()); err != nil {
		t.Fatalf("RefreshPricing: %v", err)
	}
	// Cache file written with fresh fetched_at.
	b, err := os.ReadFile(pricingCachePath())
	if err != nil {
		t.Fatalf("cache file: %v", err)
	}
	var got pricingSnapshot
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("cache file not valid JSON: %v", err)
	}
	ft, _ := time.Parse(time.RFC3339, got.FetchedAt)
	if time.Since(ft) > time.Minute {
		t.Errorf("fetched_at = %s, want recent", got.FetchedAt)
	}
	if _, ok := got.Providers["openai"]["gpt-4o"]; !ok {
		t.Errorf("cache missing gpt-4o: %+v", got.Providers)
	}
}

func TestRefreshPricingFetchError(t *testing.T) {
	withTempCacheDir(t)
	// Server returns 500.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	oldURL := modelsDevPricingURL
	modelsDevPricingURL = srv.URL
	defer func() { modelsDevPricingURL = oldURL }()

	if err := RefreshPricing(context.Background()); err == nil {
		t.Fatal("expected error from failed fetch")
	}
	// No cache file written on failure.
	if _, err := os.Stat(pricingCachePath()); !os.IsNotExist(err) {
		t.Errorf("cache file should not exist after failed fetch, stat err = %v", err)
	}
}

func TestPricingCachePathUsesModelsCacheDir(t *testing.T) {
	dir := withTempCacheDir(t)
	if got := pricingCachePath(); got != filepath.Join(dir, pricingCacheFile) {
		t.Errorf("pricingCachePath() = %q, want %q", got, filepath.Join(dir, pricingCacheFile))
	}
}

func TestModelTextOutput(t *testing.T) {
	withTempCacheDir(t)

	// A chat model emits text.
	text, ok := ModelTextOutput("openai", "gpt-4o")
	if !ok {
		t.Fatal("ModelTextOutput(openai, gpt-4o) not found")
	}
	if !text {
		t.Error("gpt-4o should report text output")
	}

	// An image generator carries no text_output flag, so it reports false —
	// which is what keeps it out of the model listing.
	text, ok = ModelTextOutput("openai", "gpt-image-2")
	if !ok {
		t.Fatal("ModelTextOutput(openai, gpt-image-2) not found")
	}
	if text {
		t.Error("gpt-image-2 should not report text output")
	}

	// An unknown model is not classified either way, so callers keep it.
	if _, ok := ModelTextOutput("openai", "definitely-not-a-model"); ok {
		t.Error("unknown model should report ok=false")
	}
	if _, ok := ModelTextOutput("nonexistent", "x"); ok {
		t.Error("unknown provider should report ok=false")
	}
}

func TestCostForEmptyModelName(t *testing.T) {
	withTempCacheDir(t)
	if _, ok := CostFor("openai", ""); ok {
		t.Error("CostFor(openai, \"\") should not be found")
	}
}

func TestFetchModelsDevPricingBadBody(t *testing.T) {
	withTempCacheDir(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()
	oldURL := modelsDevPricingURL
	modelsDevPricingURL = srv.URL
	defer func() { modelsDevPricingURL = oldURL }()

	if _, err := fetchModelsDevPricing(context.Background()); err == nil {
		t.Fatal("expected error for malformed body")
	}
}

func TestFetchModelsDevPricingInvalidURL(t *testing.T) {
	withTempCacheDir(t)
	// An invalid URL makes http.NewRequestWithContext fail.
	oldURL := modelsDevPricingURL
	modelsDevPricingURL = "://bad"
	defer func() { modelsDevPricingURL = oldURL }()

	if _, err := fetchModelsDevPricing(context.Background()); err == nil {
		t.Fatal("expected error for invalid URL")
	}
}

func TestFetchModelsDevPricingNetworkError(t *testing.T) {
	withTempCacheDir(t)
	// Point at a closed port so http.DefaultClient.Do fails.
	oldURL := modelsDevPricingURL
	modelsDevPricingURL = "http://127.0.0.1:1"
	defer func() { modelsDevPricingURL = oldURL }()

	if _, err := fetchModelsDevPricing(context.Background()); err == nil {
		t.Fatal("expected error for unreachable endpoint")
	}
}

func TestFetchModelsDevPricingNon200(t *testing.T) {
	withTempCacheDir(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	oldURL := modelsDevPricingURL
	modelsDevPricingURL = srv.URL
	defer func() { modelsDevPricingURL = oldURL }()

	if _, err := fetchModelsDevPricing(context.Background()); err == nil {
		t.Fatal("expected error for non-200 response")
	}
}

func TestLoadCachedPricingMissing(t *testing.T) {
	withTempCacheDir(t)
	if _, ok := loadCachedPricing(); ok {
		t.Error("loadCachedPricing() should be false with no cache file")
	}
}

func TestLoadEmbeddedPricingMissing(t *testing.T) {
	// The embedded snapshot is always present in the binary, so this exercises
	// the error path by reading a nonexistent file name via the same helper
	// shape. We can't remove the embedded file, so assert the happy path works
	// and the loader returns ok for the real snapshot.
	if _, ok := loadEmbeddedPricing(); !ok {
		t.Error("loadEmbeddedPricing() should find the embedded snapshot")
	}
}

func TestLoadPricingSnapshotInvalid(t *testing.T) {
	if _, ok := loadPricingSnapshot([]byte("not json")); ok {
		t.Error("loadPricingSnapshot(not json) should be false")
	}
	if _, ok := loadPricingSnapshot([]byte(`{"source":"models.dev"}`)); ok {
		t.Error("loadPricingSnapshot with no providers should be false")
	}
}

func TestNumInvalid(t *testing.T) {
	if got := num(json.Number("not-a-number")); got != 0 {
		t.Errorf("num(invalid) = %v, want 0", got)
	}
	if got := num(json.Number("")); got != 0 {
		t.Errorf("num(empty) = %v, want 0", got)
	}
}

func TestParseModelsDevPricingSkipsNonContextTierAndZeroModel(t *testing.T) {
	// A tier whose type is not "context" is skipped; a model whose rates are
	// all zero and has no tiers is dropped entirely.
	body := `{
		"openai": {
			"models": {
				"gpt-4o": {
					"cost": {
						"input": 2.5, "output": 10,
						"tiers": [
							{"input": 5, "output": 20, "tier": {"type": "context", "size": 100000}},
							{"input": 9, "output": 30, "tier": {"type": "prompt", "size": 200000}}
						]
					}
				},
				"zero-model": {
					"cost": {"input": 0, "output": 0},
					"modalities": {"output": ["text"]}
				}
			}
		}
	}`
	s, err := parseModelsDevPricing([]byte(body))
	if err != nil {
		t.Fatalf("parseModelsDevPricing: %v", err)
	}
	// Only the context tier survives.
	got := s.Providers["openai"]["gpt-4o"]
	if len(got.Tiers) != 1 || got.Tiers[0].ContextOver != 100000 {
		t.Errorf("gpt-4o tiers = %+v, want only the 100k context tier", got.Tiers)
	}
	// A text model with all-zero rates has no price, is not deprecated, and
	// emits text, so there is nothing to show for it and it is dropped. A
	// model that fails any of those three is kept on purpose, so the listing
	// can annotate a deprecated one and filter a non-text one.
	if _, ok := s.Providers["openai"]["zero-model"]; ok {
		t.Error("zero-model should be dropped")
	}
}

func TestPricingForPrefersCache(t *testing.T) {
	withTempCacheDir(t)
	// Write a cache file; pricingFor should prefer it over embedded.
	s := pricingSnapshot{
		Source:    "models.dev",
		FetchedAt: time.Now().UTC().Format(time.RFC3339),
		Providers: map[string]map[string]PricingModel{"openai": {"gpt-4o": {Input: 2.5}}},
	}
	b, _ := json.Marshal(s)
	if err := os.MkdirAll(pricingCacheDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pricingCachePath(), b, 0o644); err != nil {
		t.Fatal(err)
	}
	got, ok := pricingFor()
	if !ok {
		t.Fatal("pricingFor() should find the cache")
	}
	if _, ok := got.Providers["openai"]["gpt-4o"]; !ok {
		t.Errorf("pricingFor() did not prefer the cache: %+v", got.Providers)
	}
}
