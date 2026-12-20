package atif

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// specDir holds the ATIF v2.0 schema and reference documents, copied from the
// spec repository. See its README.
const specDir = "testdata/v2.0"

var recordSchema = sync.OnceValues(func() (*jsonschema.Resolved, error) {
	load := func(name string) (*jsonschema.Schema, error) {
		data, err := os.ReadFile(filepath.Join(specDir, name))
		if err != nil {
			return nil, err
		}
		var s jsonschema.Schema
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return &s, nil
	}
	root, err := load("atif-record.schema.json")
	if err != nil {
		return nil, err
	}
	return root.Resolve(&jsonschema.ResolveOptions{
		// The schema files reference each other by relative name.
		Loader: func(uri *url.URL) (*jsonschema.Schema, error) {
			return load(path.Base(uri.Path))
		},
	})
})

// requireValidDocument fails the test unless every line of an NDJSON document
// is a valid ATIF v2.0 record and the first is a meta record of the wanted
// document type. It returns the decoded lines.
func requireValidDocument(t *testing.T, doc []byte, documentType string) []map[string]any {
	t.Helper()
	schema, err := recordSchema()
	if err != nil {
		t.Fatalf("loading the ATIF schema: %v", err)
	}
	var records []map[string]any
	for i, line := range bytes.Split(bytes.TrimRight(doc, "\n"), []byte{'\n'}) {
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("line %d is not JSON: %v\n%s", i+1, err, line)
		}
		if err := schema.Validate(rec); err != nil {
			t.Fatalf("line %d is not a valid ATIF v2.0 record: %v\n%s", i+1, err, line)
		}
		records = append(records, rec)
	}
	if len(records) == 0 {
		t.Fatal("the document is empty")
	}
	meta, _ := records[0]["meta"].(map[string]any)
	if records[0]["type"] != RecordMeta || meta["schema_version"] != SchemaVersionV2 || meta["document_type"] != documentType {
		t.Fatalf("line 1 = %v, want a %s meta record of type %q", records[0], SchemaVersionV2, documentType)
	}
	return records
}

// TestSchemaRejectsInvalidRecord checks the validator the other tests lean
// on: a schema that accepted everything would make them all pass vacuously.
func TestSchemaRejectsInvalidRecord(t *testing.T) {
	schema, err := recordSchema()
	if err != nil {
		t.Fatalf("loading the ATIF schema: %v", err)
	}
	for name, line := range map[string]string{
		"unknown field":       `{"type":"event","trajectory_id":"t","event":{"event_id":"e","timestamp":"2026-10-30T18:00:00Z","step":{"source":"user","mesage":"hi"}}}`,
		"missing timestamp":   `{"type":"event","trajectory_id":"t","event":{"event_id":"e","step":{"source":"user"}}}`,
		"missing trajectory":  `{"type":"event","event":{"event_id":"e","timestamp":"2026-10-30T18:00:00Z","step":{"source":"user"}}}`,
		"two part payloads":   `{"type":"event","trajectory_id":"t","event":{"event_id":"e","timestamp":"2026-10-30T18:00:00Z","step":{"source":"user","content":[{"text":"a","action_id":"b"}]}}}`,
		"cache without input": `{"type":"event","trajectory_id":"t","event":{"event_id":"e","timestamp":"2026-10-30T18:00:00Z","step":{"source":"agent","metrics":{"cache_read_tokens":5}}}}`,
	} {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := schema.Validate(rec); err == nil {
			t.Errorf("%s: the schema accepted an invalid record", name)
		}
	}
}

// TestSpecExamplesAreValid checks the schema wiring against documents known
// to be valid.
func TestSpecExamplesAreValid(t *testing.T) {
	for name, documentType := range map[string]string{
		"session.atif-e.jsonl": DocumentEvents,
		"session.atif.jsonl":   DocumentTrajectories,
	} {
		data, err := os.ReadFile(filepath.Join(specDir, name))
		if err != nil {
			t.Fatal(err)
		}
		requireValidDocument(t, data, documentType)
	}
}
