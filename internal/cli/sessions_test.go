package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/dimetron/pi-go/internal/atif"
	pisession "github.com/dimetron/pi-go/internal/session"
)

func TestParseAge(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"90d":  90 * 24 * time.Hour,
		"12w":  12 * 7 * 24 * time.Hour,
		"720h": 720 * time.Hour,
	} {
		got, err := parseAge(in)
		if err != nil || got != want {
			t.Errorf("parseAge(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "90", "d", "-3d", "-1h", "0h", "soon"} {
		if got, err := parseAge(in); err == nil {
			t.Errorf("parseAge(%q) = %v, want an error", in, got)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0:                "0 B",
		1023:             "1023 B",
		1024:             "1.0 KiB",
		1536:             "1.5 KiB",
		5 << 20:          "5.0 MiB",
		2362232012:       "2.2 GiB",
		3 << 40:          "3.0 TiB",
		5000 * (1 << 40): "5000.0 TiB",
	} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// sessionForCLI records a one-message session and returns its ID.
func sessionForCLI(t *testing.T, dir string) string {
	t.Helper()
	svc, err := pisession.NewFileService(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	resp, err := svc.Create(ctx, &session.CreateRequest{AppName: "pi-go", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	ev := &session.Event{ID: "e1", Author: "user", Timestamp: time.Now()}
	ev.Content = genai.NewContentFromText("hello", genai.RoleUser)
	if err := svc.AppendEvent(ctx, resp.Session, ev); err != nil {
		t.Fatal(err)
	}
	return resp.Session.ID()
}

func runSessionsCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newSessionsCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestSessionsExportCmd(t *testing.T) {
	dir := t.TempDir()
	id := sessionForCLI(t, dir)

	// Default: the trajectories document is written beside the events document.
	out, err := runSessionsCmd(t, "export", id, "--session-dir", dir)
	if err != nil {
		t.Fatalf("export: %v\n%s", err, out)
	}
	want := filepath.Join(dir, id, atif.TrajectoriesFileName)
	if strings.TrimSpace(out) != want {
		t.Errorf("printed %q, want the path %q", out, want)
	}
	data, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"document_type":"trajectories"`)) || !bytes.Contains(data, []byte(`"type":"step"`)) {
		t.Errorf("the exported file is not a trajectories document with steps:\n%s", data)
	}

	// -o - writes the document to stdout and no file.
	stdout, err := runSessionsCmd(t, "export", id, "--session-dir", dir, "-o", "-")
	if err != nil {
		t.Fatalf("export -o -: %v", err)
	}
	if !strings.HasPrefix(stdout, `{"type":"meta"`) {
		t.Errorf("stdout does not start with the meta record: %.80s", stdout)
	}

	// A failed export leaves no file behind.
	target := filepath.Join(dir, "missing.atif.jsonl")
	if _, err := runSessionsCmd(t, "export", "no-such-session", "--session-dir", dir, "-o", target); err == nil {
		t.Error("exporting a missing session succeeded")
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if _, statErr := os.Stat(target); statErr == nil || len(leftovers) > 0 {
		t.Errorf("a failed export left files behind: target exists=%v, temp files=%v", statErr == nil, leftovers)
	}
}

func TestSessionsArchiveCmd(t *testing.T) {
	dir := t.TempDir()
	id := sessionForCLI(t, dir)
	sessionDir := filepath.Join(dir, id)

	// The flag is required: archiving must never run on an implied cutoff.
	if _, err := runSessionsCmd(t, "archive", "--session-dir", dir); err == nil {
		t.Fatal("archive ran without --older-than")
	}

	// A session written just now is kept by any sensible cutoff.
	out, err := runSessionsCmd(t, "archive", "--older-than", "1d", "--session-dir", dir)
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if !strings.Contains(out, "Archived 0 sessions") || !strings.Contains(out, "kept 1") {
		t.Errorf("output = %q", out)
	}

	// Backdate it and it is reported by a dry run, then moved.
	metaPath := filepath.Join(sessionDir, "meta.json")
	meta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	year := time.Now().Format("2006")
	aged := strings.Replace(string(meta), `"updatedAt": "`+year, `"updatedAt": "2020`, 1)
	if aged == string(meta) {
		aged = strings.Replace(string(meta), `"updatedAt":"`+year, `"updatedAt":"2020`, 1)
	}
	if aged == string(meta) {
		t.Fatalf("could not backdate meta.json:\n%s", meta)
	}
	if err := os.WriteFile(metaPath, []byte(aged), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err = runSessionsCmd(t, "archive", "--older-than", "90d", "--dry-run", "--session-dir", dir)
	if err != nil {
		t.Fatalf("archive --dry-run: %v", err)
	}
	if !strings.Contains(out, "Would archive 1 sessions") {
		t.Errorf("dry-run output = %q", out)
	}
	if _, err := os.Stat(sessionDir); err != nil {
		t.Fatal("a dry run moved the session")
	}

	out, err = runSessionsCmd(t, "archive", "--older-than", "90d", "--session-dir", dir)
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if !strings.Contains(out, "Archived 1 sessions") {
		t.Errorf("output = %q", out)
	}
	if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
		t.Error("the session is still in the sessions directory")
	}
	found, _ := filepath.Glob(filepath.Join(dir, "archive", "*", "*", "*", id, "events.jsonl"))
	if len(found) != 1 {
		t.Errorf("the session's events are not in the archive: %v", found)
	}
}

// TestSessionsCmdUsesTheConfiguredDirectory checks that without --session-dir
// the commands work on the sessions directory pi itself uses.
func TestSessionsCmdUsesTheConfiguredDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_SESSIONS_DIR", dir)
	sessionForCLI(t, dir)

	out, err := runSessionsCmd(t, "archive", "--older-than", "1d", "--dry-run")
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if !strings.Contains(out, "Would archive 0 sessions") || !strings.Contains(out, "kept 1") {
		t.Errorf("output = %q", out)
	}
	if _, err := runSessionsCmd(t, "archive", "--older-than", "soon"); err == nil {
		t.Error("an unparseable age was accepted")
	}
}
