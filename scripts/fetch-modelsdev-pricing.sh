#!/usr/bin/env bash
# fetch-modelsdev-pricing: regenerate the embedded models.dev pricing snapshot
# under internal/provider/modeldata/modelsdev-pricing.json from
# https://models.dev/api.json.
#
# The full models.dev API is ~4.4 MiB across 200+ providers; the embedded file
# keeps only the providers pi-go supports and only the rate fields cost
# estimation needs, so it stays ~60 KiB. The snapshot carries a fetched_at
# timestamp; the runtime refreshes it from the same endpoint when it is more
# than a day old.
set -euo pipefail

cd "$(dirname "$0")/.."

URL="https://models.dev/api.json"
OUT="internal/provider/modeldata/modelsdev-pricing.json"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

echo "fetching $URL..."
if ! curl -fsSL --max-time 60 "$URL" -o "$WORK/api.json"; then
  echo "FAILED: could not fetch $URL (keeping existing $OUT)" >&2
  exit 1
fi

if ! command -v python3 > /dev/null 2>&1; then
  echo "FAILED: python3 is required to compact the snapshot (keeping existing $OUT)" >&2
  exit 1
fi

# Compact the API to the supported providers and rate fields, and pin fetched_at
# to the fetch date at midnight UTC so a re-fetch with unchanged data produces
# no diff.
python3 - "$WORK/api.json" "$WORK/compact.json" <<'PY'
import json, sys, datetime

src, dst = sys.argv[1], sys.argv[2]
api = json.load(open(src))

# pi-go provider name -> models.dev source id.
provs = {
    "openai": "openai",
    "anthropic": "anthropic",
    "gemini": "google",
    "mistral": "mistral",
    "xai": "xai",
    "azure": "azure",
    "openrouter": "openrouter",
}

out = {
    "source": "models.dev",
    "fetched_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT00:00:00Z"),
    "providers": {},
}
for pigo, srcid in provs.items():
    if srcid not in api:
        continue
    models = {}
    for mid, m in api[srcid].get("models", {}).items():
        cost = m.get("cost")
        deprecated = m.get("status") == "deprecated"
        mods = m.get("modalities", {})
        text_output = "text" in mods.get("output", [])
        # Keep a model when it has a price, is deprecated, or does not emit
        # text output. The last two are kept so the listing can annotate and
        # filter them; a priced text model is the normal case.
        if not cost and not deprecated and text_output:
            continue
        entry = {}
        if cost:
            for k in ("input", "output", "cache_read", "cache_write"):
                if k in cost and cost[k] is not None:
                    entry[k] = cost[k]
            tiers = []
            for t in cost.get("tiers", []):
                if t.get("tier", {}).get("type") != "context":
                    continue
                tr = {"context_over": t["tier"]["size"]}
                for k in ("input", "output", "cache_read", "cache_write"):
                    if k in t and t[k] is not None:
                        tr[k] = t[k]
                tiers.append(tr)
            if tiers:
                entry["tiers"] = tiers
        if m.get("release_date"):
            entry["release_date"] = m["release_date"]
        if deprecated:
            entry["deprecated"] = True
        if text_output:
            entry["text_output"] = True
        if entry:
            models[mid] = entry
    if models:
        out["providers"][pigo] = models

if not out["providers"]:
    sys.exit("FAILED: no supported priced models in API")

# Curated overrides: models a provider still serves but models.dev no longer
# publishes a rate for. The listing catalog (models-<provider>.json) and the
# pricing snapshot are refreshed from different sources, so a model can survive
# in the former while disappearing from the latter. Prefix matching in
# lookupPricing then resolves nothing, and the model silently drops out of cost
# estimation and out of the "Price" column, while still being offered.
#
# Without this, OpenAI's gpt-5-search-api lost its rate when models.dev dropped
# the general gpt-5 entry it used to inherit from. The rate below is the one
# llm-prices carries for the same model.
#
# Entries here are added only when the model is absent from the API response, so
# upstream always wins once it publishes the model again — this is a floor, not
# an override.
curated = {
    "openai": {
        "gpt-5-search-api": {
            "input": 1.25,
            "output": 10,
            "cache_read": 0.125,
            "release_date": "2025-08-07",
            "text_output": True,
        },
    },
}
for pigo, entries in curated.items():
    prov = out["providers"].setdefault(pigo, {})
    for mid, entry in entries.items():
        if mid not in prov:
            prov[mid] = entry

with open(dst, "w") as f:
    json.dump(out, f, indent=1)
    f.write("\n")
PY

# Validate the compacted output parses and has the expected shape.
if ! python3 -c "import json,sys; d=json.load(open('$WORK/compact.json')); assert d['source']=='models.dev'; assert d['providers']" 2>/dev/null; then
  echo "FAILED: compacted snapshot is not valid (keeping existing $OUT)" >&2
  exit 1
fi

mv "$WORK/compact.json" "$OUT"
echo "wrote $OUT ($(wc -c < "$OUT") bytes)"
