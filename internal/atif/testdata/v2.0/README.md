# ATIF v2.0 reference files

Copied unmodified from `spec/v2.0/` of
[harbor-framework/atif](https://github.com/harbor-framework/atif) (Apache-2.0),
as published with the v2.0 release of 2026-12-18:

- `atif-record.schema.json`, `common-defs.schema.json`,
  `canonical-actions.schema.json` — the JSON Schema (draft 2020-12) for one
  NDJSON line, from `schema/`.
- `session.atif-e.jsonl`, `session.atif.jsonl` — the reference events document
  and the trajectories document it consolidates to, from `examples/`.

The tests validate every line pi-go writes against the schema and check
`Consolidate` against the reference pair. Refresh them together when the spec
publishes a new minor version.
