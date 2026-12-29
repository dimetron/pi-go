package atif

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Stats written before the first message must leave a valid document that still
// consolidates, with the record carried over.
func TestAppendExtension(t *testing.T) {
	path := filepath.Join(t.TempDir(), EventsFileName)
	w := NewEventWriter(path, SessionMeta{SessionID: "s1", AgentName: "pi-go", Version: "v"})
	if err := w.AppendExtension(time.Now(), map[string]any{"event": "checkpoint", "files": 3}); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	records := requireValidDocument(t, doc, DocumentEvents)
	if last := records[len(records)-1]; last["type"] != RecordExtension {
		t.Errorf("last record = %v", last)
	}
	var out bytes.Buffer
	if err := Consolidate(bytes.NewReader(doc), &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out.Bytes(), []byte(`"checkpoint"`)) {
		t.Errorf("consolidation lost the record: %s", out.String())
	}
}
