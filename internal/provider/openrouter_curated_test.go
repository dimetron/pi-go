package provider

import (
	"slices"
	"testing"
)

// TestOpenRouterCuratedIDsSurviveAnAllowlistedFeed pins the three IDs the
// 2026-12-20 refresh dropped for an account-level reason rather than an
// upstream one.
//
// OpenRouter filters GET /v1/models by the account's allowed-providers
// setting before answering, so a model the site still lists and still serves
// vanishes from the feed `make fetch-models` reads. These three are served
// only by deepinfra, which this account excludes: authenticated, the response
// carries 252 models and none of them; unauthenticated the same endpoint
// returns 479 and includes all three, priced and text-output.
//
// Without a curated entry, CatalogFor's only other source for openrouter is
// the regenerated snapshot — which is replaced wholesale on every refresh — so
// ValidateModel rejects the IDs outright. This is the failure CatalogFor's own
// doc comment names, and the one TestCatalogForCacheDoesNotShadowOtherSources
// guards from the other side.
func TestOpenRouterCuratedIDsSurviveAnAllowlistedFeed(t *testing.T) {
	withTempCacheDir(t)
	ids := CatalogFor("openrouter")
	for _, want := range []string{"z-ai/glm-4.6", "z-ai/glm-4.7", "z-ai/glm-5.1"} {
		if !slices.Contains(ids, want) {
			t.Errorf("CatalogFor(openrouter) is missing the curated id %q; an "+
				"allowlist-filtered live feed would drop it on the next refresh", want)
		}
	}
}
