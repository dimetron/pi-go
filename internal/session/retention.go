package session

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"google.golang.org/adk/v2/session"

	"github.com/dimetron/pi-go/internal/atif"
)

// BaseDir returns the directory the service keeps one subdirectory per
// session in.
func (s *FileService) BaseDir() string { return s.baseDir }

// archiveDirName is the directory under the sessions root that archived
// sessions are moved into. It is not a session.
const archiveDirName = "archive"

// ArchivedSession is one session ArchiveOlderThan archived, or would archive.
type ArchivedSession struct {
	ID        string
	UpdatedAt time.Time
	Bytes     int64
}

// ArchiveReport summarizes an ArchiveOlderThan run.
type ArchiveReport struct {
	// Sessions are the sessions last updated before the cutoff, oldest first.
	Sessions []ArchivedSession
	// Bytes is their total size on disk.
	Bytes int64
	// Kept counts the sessions updated at or after the cutoff.
	Kept int
	// Unreadable counts directories whose metadata could not be read. They
	// are left alone: without metadata there is no age to judge them by.
	Unreadable int
}

// ArchiveOlderThan moves every session last updated before cutoff into the
// archive directory, the same place Delete moves a single session. Nothing is
// removed from disk. With dryRun it only reports what it would move.
//
// Sessions accumulate without bound otherwise: every run of the agent adds a
// directory, and tools that scan the sessions root pay for all of them.
func (s *FileService) ArchiveOlderThan(ctx context.Context, cutoff time.Time, dryRun bool) (ArchiveReport, error) {
	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		return ArchiveReport{}, fmt.Errorf("reading sessions dir: %w", err)
	}

	var report ArchiveReport
	metas := make(map[string]*Meta)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == archiveDirName {
			continue
		}
		dir := filepath.Join(s.baseDir, entry.Name())
		meta, err := readMeta(dir)
		if err != nil || meta.ID == "" || meta.AppName == "" || meta.UserID == "" {
			report.Unreadable++
			continue
		}
		if !meta.UpdatedAt.Before(cutoff) {
			report.Kept++
			continue
		}
		size := dirSize(dir)
		report.Sessions = append(report.Sessions, ArchivedSession{ID: entry.Name(), UpdatedAt: meta.UpdatedAt, Bytes: size})
		report.Bytes += size
		metas[entry.Name()] = meta
	}
	sort.Slice(report.Sessions, func(i, j int) bool {
		return report.Sessions[i].UpdatedAt.Before(report.Sessions[j].UpdatedAt)
	})
	if dryRun {
		return report, nil
	}
	for i, old := range report.Sessions {
		if err := ctx.Err(); err != nil {
			report.Sessions = report.Sessions[:i]
			return report, err
		}
		meta := metas[old.ID]
		req := &session.DeleteRequest{AppName: meta.AppName, UserID: meta.UserID, SessionID: old.ID}
		if err := s.Archive(ctx, req); err != nil {
			report.Sessions = report.Sessions[:i]
			return report, fmt.Errorf("archiving session %s: %w", old.ID, err)
		}
	}
	return report, nil
}

// dirSize returns the total size of the regular files under dir. Files that
// cannot be read are counted as empty; the figure is for a report.
func dirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil //nolint:nilerr // an unreadable entry counts as empty
		}
		if info, infoErr := d.Info(); infoErr == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// ExportTrajectory writes the session's ATIF v2.0 trajectories document to w:
// the consolidated form of its events document, which is what evaluation
// harnesses read. A session recorded before pi-go wrote v2 is given its
// events document first, from its event log.
func (s *FileService) ExportTrajectory(sessionID string, w io.Writer) error {
	// Loading backfills the events document when it is missing.
	s.mu.Lock()
	_, err := s.loadSessionUnchecked(sessionID)
	s.mu.Unlock()
	if err != nil {
		return err
	}

	f, err := os.Open(filepath.Join(s.baseDir, sessionID, atif.EventsFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("session %s has no events to export", sessionID)
		}
		return err
	}
	defer f.Close()
	return atif.Consolidate(f, w)
}
