// Package checkpoint snapshots a project's working tree into a git directory
// of pi-go's own, so a user can undo what a turn did (including what `bash`
// did) without touching their index, branches or history.
//
// The store lives under a session directory; its work tree is the project.
// A snapshot is `git add -A` plus `git write-tree`; the resulting tree id is
// the checkpoint. Restore first snapshots the current state (so the restore
// can itself be undone), then makes the project match the target tree,
// deleting files created since. Ignored files are never stored and so never
// touched.
//
// The store borrows the project's own git objects (objects/info/alternates), so
// a snapshot writes only content git does not have yet. A `git gc` in the
// project can remove a borrowed object that nothing else refers to; Restore
// checks that every object it needs is there before it changes a file.
//
// Nothing here writes to stdout or stderr: git output is captured.
package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Reason says why checkpoints are off.
type Reason string

// Reasons a store refuses to work.
const (
	ReasonHomeDir      Reason = "home_dir"
	ReasonRoot         Reason = "root_dir"
	ReasonNoGit        Reason = "no_git"
	ReasonNotRepo      Reason = "not_git_repo"
	ReasonTooManyFiles Reason = "too_many_files"
	ReasonTooLarge     Reason = "too_large"
	ReasonStoreFull    Reason = "store_full"
	ReasonSlowSnapshot Reason = "slow_first_snapshot"
)

// DisabledError is returned when checkpoints are not available. Callers use
// errors.As and show Reason (and Detail) in a notice.
type DisabledError struct {
	Reason Reason
	Detail string
}

func (e *DisabledError) Error() string {
	if e.Detail == "" {
		return "checkpoints disabled: " + string(e.Reason)
	}
	return "checkpoints disabled: " + string(e.Reason) + ": " + e.Detail
}

// Disabled reports whether err is a DisabledError and returns it.
func Disabled(err error) (*DisabledError, bool) {
	var d *DisabledError
	if errors.As(err, &d) {
		return d, true
	}
	return nil, false
}

// Default limits (see specs/features/COD/003-agent-core/research/spikes.md, K3).
const (
	DefaultMaxFileSize          = 2 << 20
	DefaultMaxFiles             = 20000
	DefaultMaxTotalBytes        = 1 << 30
	DefaultMaxStoreBytes        = 2 << 30
	DefaultFirstSnapshotTimeout = 5 * time.Second
	DefaultSnapshotTimeout      = 60 * time.Second

	// maxSlowFirst is how many times the first snapshot may time out before the
	// store gives up. One slow attempt can just mean a busy machine.
	maxSlowFirst = 3
)

// Config configures a Store. Zero limits mean the defaults.
type Config struct {
	SessionDir string // the store is SessionDir/checkpoint
	Project    string // the work tree
	Home       string // override for $HOME detection (tests); default os.UserHomeDir

	MaxFileSize          int64 // untracked files above this are skipped
	MaxFiles             int
	MaxTotalBytes        int64
	MaxStoreBytes        int64
	FirstSnapshotTimeout time.Duration
	SnapshotTimeout      time.Duration
}

// NotCovered is a nested repository or submodule, which is not checkpointed.
type NotCovered struct {
	Path string // slash-separated, relative to the project
	Kind string // "nested repository" or "submodule"
}

// Snapshot is one checkpoint.
type Snapshot struct {
	Tree         string // git tree id; pass to Preview and Restore
	At           time.Time
	Files        int
	SkippedLarge []string // untracked files over MaxFileSize, left out
	NotCovered   []NotCovered
}

// Kind says what a restore does to a file.
type Kind string

// Change kinds.
const (
	KindModify  Kind = "modified"  // content reverts
	KindRecreat Kind = "recreated" // deleted since; comes back
	KindDelete  Kind = "deleted"   // created since; removed
)

// Change is one file a restore would touch.
type Change struct {
	Path string // slash-separated, relative to the project
	Kind Kind
}

// Preview lists what Restore(Target) would do right now.
type Preview struct {
	Target  string
	Current Snapshot // the state as of this call
	Changes []Change
}

// Result is what a Restore did.
type Result struct {
	Undo    Snapshot // state before the restore; Restore(Undo.Tree) undoes it
	Changes []Change
}

// Store is a checkpoint store for one project.
type Store struct {
	cfg     Config
	dir     string
	project string
	env     []string

	mu        sync.Mutex
	disabled  *DisabledError
	slowFirst int // first snapshots that timed out
}

var treeRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// Open prepares a store. It returns a *DisabledError when the project is
// unsuitable (home, root, no git, not a repository).
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.SessionDir == "" || cfg.Project == "" {
		return nil, errors.New("checkpoint: SessionDir and Project are required")
	}
	if cfg.MaxFileSize <= 0 {
		cfg.MaxFileSize = DefaultMaxFileSize
	}
	if cfg.MaxFiles <= 0 {
		cfg.MaxFiles = DefaultMaxFiles
	}
	if cfg.MaxTotalBytes <= 0 {
		cfg.MaxTotalBytes = DefaultMaxTotalBytes
	}
	if cfg.MaxStoreBytes <= 0 {
		cfg.MaxStoreBytes = DefaultMaxStoreBytes
	}
	if cfg.FirstSnapshotTimeout <= 0 {
		cfg.FirstSnapshotTimeout = DefaultFirstSnapshotTimeout
	}
	if cfg.SnapshotTimeout <= 0 {
		cfg.SnapshotTimeout = DefaultSnapshotTimeout
	}
	project, err := filepath.Abs(cfg.Project)
	if err != nil {
		return nil, err
	}
	if r, err := filepath.EvalSymlinks(project); err == nil {
		project = r
	}
	if filepath.Dir(project) == project {
		return nil, &DisabledError{Reason: ReasonRoot, Detail: project}
	}
	home := cfg.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" && sameDir(project, home) {
		return nil, &DisabledError{Reason: ReasonHomeDir, Detail: project}
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil, &DisabledError{Reason: ReasonNoGit, Detail: "git not found in PATH"}
	}
	s := &Store{cfg: cfg, dir: filepath.Join(cfg.SessionDir, "checkpoint"), project: project, env: cleanEnv()}
	out, err := s.run(ctx, project, nil, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return nil, &DisabledError{Reason: ReasonNotRepo, Detail: project}
	}
	if err := s.init(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Dir is the store's git directory.
func (s *Store) Dir() string { return s.dir }

// Remove deletes the store (used when the session is removed).
func (s *Store) Remove() error { return os.RemoveAll(s.dir) }

func sameDir(a, b string) bool {
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		a = ra
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ia, err1 := os.Stat(a)
	ib, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(ia, ib)
}

func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(k), "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
}

// run executes git with captured output and a cleaned environment.
func (s *Store) run(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = s.env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// store runs git against the store's git dir and the project work tree.
func (s *Store) store(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	base := []string{
		"--git-dir=" + s.dir, "--work-tree=" + s.project, "--literal-pathspecs",
		"-c", "core.autocrlf=false", "-c", "core.safecrlf=false", "-c", "core.eol=lf",
		"-c", "core.quotepath=false", "-c", "core.longpaths=true",
		"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		"-c", "gc.auto=0", "-c", "core.compression=1",
		"-c", "advice.addIgnoredFile=false",
	}
	return s.run(ctx, s.project, stdin, append(base, args...)...)
}

func (s *Store) init(ctx context.Context) error {
	if err := os.MkdirAll(s.cfg.SessionDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(s.dir, 0o700)
	if _, err := os.Stat(filepath.Join(s.dir, "HEAD")); err != nil {
		if _, err := s.run(ctx, s.dir, nil, "init", "--bare", "--quiet", s.dir); err != nil {
			return err
		}
	}
	for k, v := range map[string]string{"core.bare": "false", "core.autocrlf": "false", "gc.auto": "0"} {
		if _, err := s.run(ctx, s.dir, nil, "--git-dir="+s.dir, "config", k, v); err != nil {
			return err
		}
	}
	if err := s.borrowObjects(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(s.dir, "info"), 0o700); err != nil {
		return err
	}
	// info/attributes outranks the project's .gitattributes: store bytes as
	// they are, never run a clean filter (LFS) or convert line endings.
	return os.WriteFile(filepath.Join(s.dir, "info", "attributes"),
		[]byte("* -text -filter -ident -working-tree-encoding\n"), 0o600)
}

// borrowObjects lets the store read the project's objects, so that git add
// writes only what the project does not have. Without it the first snapshot
// copies every file. It is an optimization: when the project's object directory
// cannot be used the store keeps its own copies.
func (s *Store) borrowObjects(ctx context.Context) error {
	out, err := s.run(ctx, s.project, nil, "rev-parse", "--git-path", "objects")
	if err != nil {
		return ctx.Err()
	}
	dir := strings.TrimSuffix(strings.TrimSuffix(string(out), "\n"), "\r")
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(s.project, dir)
	}
	if fi, statErr := os.Stat(dir); statErr != nil || !fi.IsDir() || strings.ContainsAny(dir, "\n\r") {
		return nil //nolint:nilerr // not usable: keep own copies
	}
	// Objects of another hash cannot be shared.
	theirs, err1 := s.run(ctx, s.project, nil, "rev-parse", "--show-object-format")
	ours, err2 := s.run(ctx, s.dir, nil, "--git-dir="+s.dir, "rev-parse", "--show-object-format")
	if err1 != nil || err2 != nil || !bytes.Equal(theirs, ours) {
		return ctx.Err()
	}
	info := filepath.Join(s.dir, "objects", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(info, "alternates"), []byte(filepath.ToSlash(dir)+"\n"), 0o600)
}

// scan is the enumeration of the project for one snapshot.
type scan struct {
	files      int
	total      int64
	skipped    []string
	notCovered []NotCovered
	exclude    []string // generated patterns
	covered    map[string]bool
}

func (s *Store) enumerate(ctx context.Context) (*scan, error) {
	sc := &scan{covered: map[string]bool{}}
	cached, err := s.run(ctx, s.project, nil, "ls-files", "-z", "-s")
	if err != nil {
		return nil, err
	}
	for _, rec := range strings.Split(string(cached), "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		if strings.HasPrefix(meta, "160000 ") {
			sc.notCovered = append(sc.notCovered, NotCovered{Path: path, Kind: "submodule"})
			sc.exclude = append(sc.exclude, excludePattern(path, true))
			continue
		}
		sc.files++
		sc.covered[path] = true
		if fi, err := os.Lstat(filepath.Join(s.project, filepath.FromSlash(path))); err == nil {
			sc.total += fi.Size()
		}
	}
	untracked, err := s.run(ctx, s.project, nil, "ls-files", "-z", "-o", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	storeRel := s.relToProject(s.dir)
	for _, path := range strings.Split(string(untracked), "\x00") {
		if path == "" {
			continue
		}
		if strings.HasSuffix(path, "/") { // nested repository
			p := strings.TrimSuffix(path, "/")
			sc.notCovered = append(sc.notCovered, NotCovered{Path: p, Kind: "nested repository"})
			sc.exclude = append(sc.exclude, excludePattern(p, true))
			continue
		}
		if storeRel != "" && (path == storeRel || strings.HasPrefix(path, storeRel+"/")) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(s.project, filepath.FromSlash(path)))
		if err != nil {
			continue
		}
		if fi.Mode().IsRegular() && fi.Size() > s.cfg.MaxFileSize {
			sc.skipped = append(sc.skipped, path)
			sc.exclude = append(sc.exclude, excludePattern(path, false))
			continue
		}
		sc.files++
		sc.covered[path] = true
		sc.total += fi.Size()
	}
	sort.Strings(sc.skipped)
	return sc, nil
}

func (s *Store) relToProject(p string) string {
	rel, err := filepath.Rel(s.project, p)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.ToSlash(rel)
}

// excludePattern anchors p at the root and escapes glob characters.
func excludePattern(p string, dir bool) string {
	var b strings.Builder
	b.WriteByte('/')
	for _, r := range p {
		switch r {
		case '\\', '*', '?', '[', ']', ' ':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n', '\r': // cannot be written in a pattern line
			b.WriteByte('?')
		default:
			b.WriteRune(r)
		}
	}
	if dir {
		b.WriteByte('/')
	}
	return b.String()
}

// writeExclude installs the store's exclude file: the project's own
// info/exclude (a separate git dir does not read it), always-skipped paths and
// the generated large-file entries.
func (s *Store) writeExclude(ctx context.Context, sc *scan) error {
	var b strings.Builder
	if out, err := s.run(ctx, s.project, nil, "rev-parse", "--git-path", "info/exclude"); err == nil {
		p := strings.TrimSpace(string(out))
		if !filepath.IsAbs(p) {
			p = filepath.Join(s.project, p)
		}
		if data, err := os.ReadFile(p); err == nil {
			b.Write(data)
			b.WriteByte('\n')
		}
	}
	b.WriteString("/.pi-go/\n")
	if rel := s.relToProject(s.dir); rel != "" {
		b.WriteString(excludePattern(rel, true) + "\n")
	}
	for _, p := range sc.exclude {
		b.WriteString(p + "\n")
	}
	return os.WriteFile(filepath.Join(s.dir, "info", "exclude"), []byte(b.String()), 0o600)
}

func dirSize(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return fs.SkipDir //nolint:nilerr // unreadable entries are not counted
		}
		if !d.IsDir() {
			if fi, ierr := d.Info(); ierr == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// Snapshot records the current state of the project.
func (s *Store) Snapshot(ctx context.Context) (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked(ctx)
}

func (s *Store) snapshotLocked(ctx context.Context) (Snapshot, error) {
	if s.disabled != nil {
		return Snapshot{}, s.disabled
	}
	if n := dirSize(s.dir); n > s.cfg.MaxStoreBytes {
		return Snapshot{}, &DisabledError{Reason: ReasonStoreFull, Detail: fmt.Sprintf("%d bytes", n)}
	}
	_, statErr := os.Stat(filepath.Join(s.dir, "index"))
	first := statErr != nil
	timeout := s.cfg.SnapshotTimeout
	if first {
		timeout = s.cfg.FirstSnapshotTimeout
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	snap, err := s.snapshotOnce(tctx)
	if err == nil {
		return snap, nil
	}
	if _, ok := Disabled(err); ok {
		return Snapshot{}, err
	}
	if tctx.Err() != nil && ctx.Err() == nil { // our time box, not the caller's cancel
		_ = os.Remove(filepath.Join(s.dir, "index.lock"))
		if first {
			if s.slowFirst++; s.slowFirst >= maxSlowFirst {
				s.disabled = &DisabledError{Reason: ReasonSlowSnapshot, Detail: fmt.Sprintf("%s, %d times", timeout, s.slowFirst)}
				return Snapshot{}, s.disabled
			}
		}
		return Snapshot{}, fmt.Errorf("checkpoint: snapshot timed out after %s", timeout)
	}
	if ctx.Err() != nil {
		_ = os.Remove(filepath.Join(s.dir, "index.lock"))
	}
	return Snapshot{}, err
}

func (s *Store) snapshotOnce(ctx context.Context) (Snapshot, error) {
	sc, err := s.enumerate(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	if sc.files > s.cfg.MaxFiles {
		return Snapshot{}, &DisabledError{Reason: ReasonTooManyFiles, Detail: strconv.Itoa(sc.files) + " files"}
	}
	if sc.total > s.cfg.MaxTotalBytes {
		return Snapshot{}, &DisabledError{Reason: ReasonTooLarge, Detail: strconv.FormatInt(sc.total, 10) + " bytes"}
	}
	if err := s.writeExclude(ctx, sc); err != nil {
		return Snapshot{}, err
	}
	if err := s.dropUncovered(ctx, sc); err != nil {
		return Snapshot{}, err
	}
	if _, err := s.store(ctx, nil, "add", "-A", "--ignore-errors"); err != nil {
		return Snapshot{}, err
	}
	out, err := s.store(ctx, nil, "write-tree")
	if err != nil {
		return Snapshot{}, err
	}
	tree := strings.TrimSpace(string(out))
	if !treeRE.MatchString(tree) {
		return Snapshot{}, fmt.Errorf("checkpoint: unexpected tree id %q", tree)
	}
	if len(sc.skipped) > 0 {
		s.saveSkipped(tree, sc.skipped)
	}
	return Snapshot{Tree: tree, At: time.Now(), Files: sc.files, SkippedLarge: sc.skipped, NotCovered: sc.notCovered}, nil
}

// dropUncovered takes files out of the store's index that an earlier snapshot
// held and this one must leave out: an untracked file that has grown past
// MaxFileSize or is ignored by now. Exclude patterns do not apply to a path
// already in the index, so `git add` would go on storing it.
func (s *Store) dropUncovered(ctx context.Context, sc *scan) error {
	out, err := s.store(ctx, nil, "ls-files", "-z")
	if err != nil {
		return err
	}
	var gone bytes.Buffer
	for _, path := range strings.Split(string(out), "\x00") {
		if path != "" && !sc.covered[path] {
			gone.WriteString(path + "\x00")
		}
	}
	if gone.Len() == 0 {
		return nil
	}
	_, err = s.store(ctx, gone.Bytes(), "update-index", "--force-remove", "-z", "--stdin")
	return err
}

// The skipped list of a tree is kept so a restore does not delete a file that
// existed, but was too large to store, when that tree was taken.
func (s *Store) skippedPath(tree string) string {
	return filepath.Join(s.dir, "pi-skipped", tree+".json")
}

func (s *Store) saveSkipped(tree string, skipped []string) {
	if err := os.MkdirAll(filepath.Dir(s.skippedPath(tree)), 0o700); err != nil {
		return
	}
	data, _ := json.Marshal(skipped)
	_ = os.WriteFile(s.skippedPath(tree), data, 0o600)
}

func (s *Store) loadSkipped(tree string) map[string]bool {
	data, err := os.ReadFile(s.skippedPath(tree))
	if err != nil {
		return nil
	}
	var l []string
	if json.Unmarshal(data, &l) != nil {
		return nil
	}
	m := make(map[string]bool, len(l))
	for _, p := range l {
		m[p] = true
	}
	return m
}

func (s *Store) checkTree(ctx context.Context, tree string) error {
	if !treeRE.MatchString(tree) {
		return fmt.Errorf("checkpoint: invalid tree id %q", tree)
	}
	if _, err := s.store(ctx, nil, "cat-file", "-e", tree+"^{tree}"); err != nil {
		return fmt.Errorf("checkpoint: unknown checkpoint %s", tree)
	}
	return nil
}

func (s *Store) diff(ctx context.Context, cur, target string) ([]Change, error) {
	out, err := s.store(ctx, nil, "diff-tree", "-r", "-z", "--no-renames", "--name-status", cur, target)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(string(out), "\x00")
	var changes []Change
	for i := 0; i+1 < len(parts); i += 2 {
		var k Kind
		switch parts[i] {
		case "A":
			k = KindRecreat
		case "D":
			k = KindDelete
		default:
			k = KindModify
		}
		changes = append(changes, Change{Path: parts[i+1], Kind: k})
	}
	return changes, nil
}

// checkObjects reports an error unless the content of every file that a restore
// from cur to target writes can still be read.
func (s *Store) checkObjects(ctx context.Context, cur, target string) error {
	out, err := s.store(ctx, nil, "diff-tree", "-r", "-z", "--no-renames", "--raw", "--no-abbrev", cur, target)
	if err != nil {
		return err
	}
	var ids bytes.Buffer
	parts := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		// ":<old mode> <new mode> <old id> <new id> <status>"
		if f := strings.Fields(parts[i]); len(f) == 5 && f[4] != "D" {
			ids.WriteString(f[3] + "\n")
		}
	}
	if ids.Len() == 0 {
		return nil
	}
	out, err = s.store(ctx, ids.Bytes(), "cat-file", "--batch-check")
	if err != nil {
		return err
	}
	if n := strings.Count(string(out), " missing\n"); n > 0 {
		return fmt.Errorf("checkpoint: %d file(s) of this checkpoint were removed from the project's git objects (git gc); nothing was changed", n)
	}
	return nil
}

// Preview lists the files Restore(tree) would change, without changing any.
func (s *Store) Preview(ctx context.Context, tree string) (Preview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkTree(ctx, tree); err != nil {
		return Preview{}, err
	}
	cur, err := s.snapshotLocked(ctx)
	if err != nil {
		return Preview{}, err
	}
	changes, err := s.diff(ctx, cur.Tree, tree)
	if err != nil {
		return Preview{}, err
	}
	return Preview{Target: tree, Current: cur, Changes: s.filterChanges(tree, changes)}, nil
}

// filterChanges drops the changes a restore must not make: deleting a file that
// was too large to store in the target, and bringing back a file that is there
// but not in the current snapshot (too large or ignored by now), which would
// overwrite content nothing has saved.
func (s *Store) filterChanges(target string, changes []Change) []Change {
	skipped := s.loadSkipped(target)
	deleted := map[string]bool{}
	for _, c := range changes {
		if c.Kind == KindDelete {
			deleted[strings.ToLower(c.Path)] = true
		}
	}
	out := changes[:0:0]
	for _, c := range changes {
		if c.Kind == KindDelete && skipped[c.Path] {
			continue
		}
		// A path deleted under another case is the same file being renamed.
		if c.Kind == KindRecreat && !deleted[strings.ToLower(c.Path)] {
			fi, err := os.Lstat(filepath.Join(s.project, filepath.FromSlash(c.Path)))
			if err == nil && !fi.IsDir() {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// ErrChanged is returned by RestoreFrom when the project no longer matches the
// state the caller previewed. Nothing was restored.
var ErrChanged = errors.New("checkpoint: the files changed since the preview")

// Restore makes the project match the checkpoint tree. It snapshots the
// current state first (Result.Undo) and deletes files created since.
func (s *Store) Restore(ctx context.Context, tree string) (Result, error) {
	return s.RestoreFrom(ctx, tree, "")
}

// RestoreFrom is Restore for a caller that showed a Preview first: previewed is
// the Preview's Current.Tree. If the project has changed since, it returns
// ErrChanged and touches nothing, so no file is deleted that was not listed.
func (s *Store) RestoreFrom(ctx context.Context, tree, previewed string) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkTree(ctx, tree); err != nil {
		return Result{}, err
	}
	cur, err := s.snapshotLocked(ctx)
	if err != nil {
		return Result{}, err
	}
	if previewed != "" && cur.Tree != previewed {
		return Result{}, ErrChanged
	}
	all, err := s.diff(ctx, cur.Tree, tree)
	if err != nil {
		return Result{Undo: cur}, err
	}
	if err := s.checkObjects(ctx, cur.Tree, tree); err != nil {
		return Result{Undo: cur}, err
	}
	changes := s.filterChanges(tree, all)
	res := Result{Undo: cur, Changes: changes}

	var gone, back bytes.Buffer
	for _, c := range changes {
		if c.Kind == KindDelete {
			if err := s.removeFile(c.Path); err != nil {
				return res, err
			}
			gone.WriteString(c.Path + "\x00")
			continue
		}
		back.WriteString(c.Path + "\x00")
	}
	if gone.Len() > 0 {
		if _, err := s.store(ctx, gone.Bytes(), "update-index", "--force-remove", "-z", "--stdin"); err != nil {
			return res, err
		}
	}
	if back.Len() > 0 {
		if _, err := s.store(ctx, back.Bytes(), "restore", "--source="+tree, "--staged", "--worktree",
			"--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return res, err
		}
	}
	return res, nil
}

// removeFile deletes a file the checkpoint did not have, then any parent
// directories left empty (never the project itself).
func (s *Store) removeFile(rel string) error {
	if rel == "" || filepath.IsAbs(rel) || strings.Contains("/"+rel+"/", "/../") {
		return fmt.Errorf("checkpoint: refusing path %q", rel)
	}
	full := filepath.Join(s.project, filepath.FromSlash(rel))
	if err := os.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for d := filepath.Dir(full); d != s.project && strings.HasPrefix(d, s.project); d = filepath.Dir(d) {
		if rmErr := os.Remove(d); rmErr != nil { // not empty (or gone): stop
			_ = rmErr
			break
		}
	}
	return nil //nolint:nilerr // a directory that cannot be pruned is left in place
}
