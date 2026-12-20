package atif

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// decodeLines decodes an NDJSON document into generic values.
func decodeLines(t *testing.T, doc []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range bytes.Split(bytes.TrimRight(doc, "\n"), []byte{'\n'}) {
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("decoding %s: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// TestConsolidate_SpecExample consolidates the spec's reference events
// document and requires the result to equal the spec's reference trajectories
// document, record for record. The reference exercises reasoning and text
// folded by response_id, a tool result merged into its action, snapshot
// metrics, a retry that displaces an interrupted step onto a sibling trajectory
// in delta mode, session totals across both, and an extension record passed
// through.
func TestConsolidate_SpecExample(t *testing.T) {
	events, err := os.ReadFile(filepath.Join(specDir, "session.atif-e.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(specDir, "session.atif.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	var got bytes.Buffer
	if err := Consolidate(bytes.NewReader(events), &got); err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	requireValidDocument(t, got.Bytes(), DocumentTrajectories)

	gotRecords, wantRecords := decodeLines(t, got.Bytes()), decodeLines(t, want)
	// The creation time is when the consolidation ran.
	for _, records := range [][]map[string]any{gotRecords, wantRecords} {
		delete(records[0]["meta"].(map[string]any), "create_time")
	}
	if len(gotRecords) != len(wantRecords) {
		t.Fatalf("got %d records, want %d\n%s", len(gotRecords), len(wantRecords), got.String())
	}
	for i := range wantRecords {
		if !reflect.DeepEqual(gotRecords[i], wantRecords[i]) {
			g, _ := json.Marshal(gotRecords[i])
			w, _ := json.Marshal(wantRecords[i])
			t.Errorf("record %d differs\n got: %s\nwant: %s", i+1, g, w)
		}
	}
}

func TestConsolidate_RejectsOtherDocuments(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":             "",
		"no meta line":      `{"type":"event","trajectory_id":"t","event":{"event_id":"e"}}` + "\n",
		"trajectories type": `{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"trajectories"}}` + "\n",
	} {
		if err := Consolidate(strings.NewReader(doc), &bytes.Buffer{}); err == nil {
			t.Errorf("%s: Consolidate accepted the document", name)
		}
	}
}
