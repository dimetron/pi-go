package session

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/session"

	"github.com/dimetron/pi-go/internal/atif"
)

// agedSession creates a session with one event and backdates its metadata.
func agedSession(t *testing.T, svc *FileService, age time.Duration) string {
	t.Helper()
	ctx := context.Background()
	resp, err := svc.Create(ctx, &session.CreateRequest{AppName: "pi-go", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	id := resp.Session.ID()
	if err := svc.AppendEvent(ctx, resp.Session, atifTextEvent("e-"+id, "user", "hello", 0)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(svc.BaseDir(), id)
	meta, err := readMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.UpdatedAt = time.Now().Add(-age)
	if err := writeMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestArchiveOlderThan(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	old := agedSession(t, svc, 100*24*time.Hour)
	older := agedSession(t, svc, 200*24*time.Hour)
	recent := agedSession(t, svc, 24*time.Hour)
	// A directory that is not a session must be left alone.
	if err := os.MkdirAll(filepath.Join(dir, "not-a-session"), 0o755); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-90 * 24 * time.Hour)
	exists := func(id string) bool {
		_, err := os.Stat(filepath.Join(dir, id, "events.jsonl"))
		return err == nil
	}

	report, err := svc.ArchiveOlderThan(ctx, cutoff, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Sessions) != 2 || report.Sessions[0].ID != older || report.Sessions[1].ID != old {
		t.Fatalf("dry run would archive %+v, want %s then %s", report.Sessions, older, old)
	}
	if report.Kept != 1 || report.Unreadable != 1 || report.Bytes == 0 {
		t.Errorf("report = %+v, want 1 kept, 1 unreadable and a size", report)
	}
	if !exists(old) || !exists(older) {
		t.Fatal("a dry run moved a session")
	}

	if _, err := svc.ArchiveOlderThan(ctx, cutoff, false); err != nil {
		t.Fatal(err)
	}
	if exists(old) || exists(older) {
		t.Error("old sessions are still in the sessions directory")
	}
	if !exists(recent) {
		t.Error("a recent session was archived")
	}
	// Archived, not deleted: the files are under archive/.
	var archived []string
	_ = filepath.WalkDir(filepath.Join(dir, archiveDirName), func(path string, d os.DirEntry, _ error) error {
		if d != nil && d.Name() == "events.jsonl" {
			archived = append(archived, filepath.Base(filepath.Dir(path)))
		}
		return nil
	})
	if len(archived) != 2 {
		t.Errorf("archive holds %v, want both old sessions", archived)
	}
	// A second pass finds nothing left to do and does not descend into the archive.
	again, err := svc.ArchiveOlderThan(ctx, cutoff, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Sessions) != 0 {
		t.Errorf("a second pass archived %+v", again.Sessions)
	}
}

func TestExportTrajectory(t *testing.T) {
	svc, dir, sess := newATIFSession(t)
	ctx := context.Background()
	id := sess.ID()
	for i, text := range []string{"first", "second"} {
		if err := svc.AppendEvent(ctx, sess, atifTextEvent(string(rune('a'+i)), "user", text, time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	// A fresh service, as the export command uses, and a session whose events
	// document predates v2.
	if err := os.Remove(filepath.Join(dir, id, atif.EventsFileName)); err != nil {
		t.Fatal(err)
	}
	fresh, err := NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := fresh.ExportTrajectory(id, &out); err != nil {
		t.Fatalf("ExportTrajectory: %v", err)
	}
	records := readATIFLines(t, out.Bytes())
	if records[0].Meta == nil || records[0].Meta.DocumentType != atif.DocumentTrajectories {
		t.Fatalf("meta = %+v, want a trajectories document", records[0].Meta)
	}
	steps := 0
	for _, rec := range records {
		if rec.Type == atif.RecordStep {
			steps++
		}
	}
	if steps != 2 {
		t.Errorf("exported %d steps, want 2", steps)
	}

	err = fresh.ExportTrajectory("no-such-session", &out)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("exporting a missing session: err = %v, want not found", err)
	}
}
