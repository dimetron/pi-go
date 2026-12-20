package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/dimetron/pi-go/internal/atif"
	pisession "github.com/dimetron/pi-go/internal/session"
)

// newSessionsCmd groups the commands that manage recorded sessions on disk.
func newSessionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sessions",
		Short: "Manage recorded sessions",
	}
	cmd.AddCommand(newSessionsArchiveCmd())
	cmd.AddCommand(newSessionsExportCmd())
	return cmd
}

// newSessionsArchiveCmd is the retention command. Sessions are never removed
// by the agent, so the sessions directory grows by one entry per run; this
// moves the old ones out of the way without deleting anything.
func newSessionsArchiveCmd() *cobra.Command {
	var (
		olderThan  string
		dryRun     bool
		sessionDir string
	)
	cmd := &cobra.Command{
		Use:   "archive",
		Short: "Move sessions not updated for a while into the archive",
		Long: `Move every session last updated before the cutoff into
<sessions>/archive/YYYY/MM/DD/, the same place a deleted session goes.

Nothing is removed from disk. Archived sessions no longer appear in the session
list and are no longer scanned by session-stats.`,
		Example: `  pi sessions archive --older-than 90d --dry-run   # show what would move
  pi sessions archive --older-than 90d             # move it
  pi sessions archive --older-than 12w`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			age, err := parseAge(olderThan)
			if err != nil {
				return err
			}
			svc, err := openSessions(sessionDir)
			if err != nil {
				return err
			}
			report, err := svc.ArchiveOlderThan(cmd.Context(), time.Now().Add(-age), dryRun)
			out := cmd.OutOrStdout()
			verb := "Archived"
			if dryRun {
				verb = "Would archive"
			}
			fmt.Fprintf(out, "%s %d sessions (%s) not updated in %s; kept %d.\n",
				verb, len(report.Sessions), formatBytes(report.Bytes), olderThan, report.Kept)
			if report.Unreadable > 0 {
				fmt.Fprintf(out, "Left %d directories with unreadable metadata in place.\n", report.Unreadable)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&olderThan, "older-than", "", "Age cutoff, such as 90d, 12w or 720h (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report what would be archived without moving anything")
	cmd.Flags().StringVar(&sessionDir, "session-dir", "", "Session directory (default: ~/.pi-go/sessions)")
	_ = cmd.MarkFlagRequired("older-than")
	return cmd
}

// newSessionsExportCmd writes a session's consolidated ATIF v2.0 trajectory.
func newSessionsExportCmd() *cobra.Command {
	var (
		output     string
		sessionDir string
	)
	cmd := &cobra.Command{
		Use:   "export <session-id>",
		Short: "Write a session's ATIF v2.0 trajectory",
		Long: `Consolidate a session's ATIF v2.0 events document into the trajectories
document evaluation harnesses read: numbered steps with each tool result merged
into the call that requested it, a sibling trajectory for every line of history
a branch switch left behind, and token totals.

While a session runs pi appends to ` + atif.EventsFileName + ` in the session
directory. This command writes ` + atif.TrajectoriesFileName + ` beside it.`,
		Example: `  pi sessions export 261220-1929-b3779-5b5a4
  pi sessions export 261220-1929-b3779-5b5a4 -o -          # to stdout
  pi sessions export 261220-1929-b3779-5b5a4 -o run.atif.jsonl`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := openSessions(sessionDir)
			if err != nil {
				return err
			}
			id := args[0]
			if output == "-" {
				return svc.ExportTrajectory(id, cmd.OutOrStdout())
			}
			path := output
			if path == "" {
				path = filepath.Join(svc.BaseDir(), id, atif.TrajectoriesFileName)
			}
			if err := exportTrajectoryFile(svc, id, path); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), path)
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output file, or - for stdout (default: "+atif.TrajectoriesFileName+" in the session directory)")
	cmd.Flags().StringVar(&sessionDir, "session-dir", "", "Session directory (default: ~/.pi-go/sessions)")
	return cmd
}

// exportTrajectoryFile writes the trajectory to a temporary file and renames
// it into place, so a failed export never leaves a truncated document where a
// good one was.
func exportTrajectoryFile(svc *pisession.FileService, sessionID, path string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".atif-*.tmp")
	if err != nil {
		return fmt.Errorf("creating %s: %w", path, err)
	}
	defer os.Remove(tmp.Name())

	if err := writeAndClose(tmp, func(w io.Writer) error { return svc.ExportTrajectory(sessionID, w) }); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

func writeAndClose(f *os.File, write func(io.Writer) error) error {
	if err := write(f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func openSessions(dir string) (*pisession.FileService, error) {
	if dir == "" {
		var err error
		if dir, err = sessionsDir(); err != nil {
			return nil, err
		}
	}
	return pisession.NewFileService(dir)
}

var agePattern = regexp.MustCompile(`^(\d+)([dw])$`)

// parseAge parses an age cutoff: a count of days ("90d") or weeks ("12w"),
// or anything time.ParseDuration accepts ("720h").
func parseAge(s string) (time.Duration, error) {
	if m := agePattern.FindStringSubmatch(s); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return 0, fmt.Errorf("invalid age %q", s)
		}
		day := 24 * time.Hour
		if m[2] == "w" {
			day *= 7
		}
		return time.Duration(n) * day, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid age %q: use a count of days or weeks such as 90d or 12w, or a duration such as 720h", s)
	}
	return d, nil
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	const prefixes = "KMGT"
	v, i := float64(n)/unit, 0
	for v >= unit && i < len(prefixes)-1 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %ciB", v, prefixes[i])
}
