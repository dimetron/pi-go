// Package trust decides whether a project's own configuration files may be
// applied.
//
// pi reads three files from the nearest .pi-go directory above the working
// directory, and each of them can make it do something on the user's behalf
// without asking:
//
//	.pi-go/.env         sets process environment (PATH, BASH_ENV, *_BASE_URL, …)
//	.pi-go/config.json  hooks run through sh -c, provider base URLs, TLS settings
//	.pi-go/mcp.json     MCP servers, which are commands started at launch
//
// Those files arrive with a cloned repository, so running pi in a checkout
// used to mean running whatever the repository's author put there. This
// package is the gate: a project file is applied only when the user has
// approved that exact content.
//
// Approval is per file and pinned to a SHA-256 of the content, the way direnv
// does it. Pinning to the path alone would leave a hole: anything that can
// write the file after it was approved — a prompt-injected tool call is the
// case that matters — would inherit the approval. With the content pinned, an
// edit turns the file back into an unapproved one and the user is asked again.
//
// The package only answers "may this file be applied?". Asking the user is the
// caller's job (internal/cli), because only the caller knows whether there is
// a terminal to ask on.
package trust

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// EnvTrustAll is the explicit override: when set to a true value every
	// project file is applied without a check. It exists for containers and CI,
	// where the working tree is the deployment's own configuration and there is
	// nobody to ask. It is read from the process environment only, and a
	// project .env is not loaded until it is trusted, so a repository cannot
	// set it for itself.
	EnvTrustAll = "PI_TRUST_PROJECT"

	// EnvSessionGrants carries approvals that were given for one run only from
	// a pi process to the pi processes it starts (subagents, the web terminal).
	// It is a JSON object of absolute path to content hash, so a child applies
	// exactly what the parent's user approved and nothing that changed since.
	EnvSessionGrants = "PI_TRUSTED_FILES"

	storeFileName = "trust.json"
	storeVersion  = 1
)

// GuardedFiles are the project files the gate covers, relative to the
// directory that holds .pi-go.
var GuardedFiles = []string{
	filepath.Join(".pi-go", ".env"),
	filepath.Join(".pi-go", "config.json"),
	filepath.Join(".pi-go", "mcp.json"),
}

// File is one project file and the hash of its current content.
type File struct {
	Path   string // absolute, cleaned
	SHA256 string // hex
}

type storeEntry struct {
	SHA256    string    `json:"sha256"`
	TrustedAt time.Time `json:"trusted_at"`
}

type storeDoc struct {
	Version int                   `json:"version"`
	Files   map[string]storeEntry `json:"files"`
}

var (
	mu      sync.Mutex
	skipped = map[string]struct{}{}
)

// homeDir is the pi home directory, ~/.pi-go.
func homeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locating home directory: %w", err)
	}
	return filepath.Join(home, ".pi-go"), nil
}

// StorePath is where approvals are kept.
func StorePath() (string, error) {
	dir, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, storeFileName), nil
}

// canonical returns the absolute form of path with the directory part resolved
// through symlinks, so one file reached by two spellings (/tmp and /private/tmp
// on macOS, a symlinked checkout) is one entry. The final component is left
// alone: the approval is for the name pi will open, and the content hash is
// what ties it to what that name currently holds.
func canonical(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		abs = filepath.Join(dir, filepath.Base(abs))
	}
	return abs, nil
}

// isGlobal reports whether path is one of the user's own files in ~/.pi-go.
// Walking up from a directory under $HOME reaches ~/.pi-go like any other
// .pi-go, and those files are the user's account-wide settings, not a
// project's.
func isGlobal(abs string) bool {
	dir, err := homeDir()
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return filepath.Dir(abs) == filepath.Clean(dir)
}

// Hash returns the hex SHA-256 of the file's content.
func Hash(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// trustAll reports whether the explicit override is set.
func trustAll() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvTrustAll))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func sessionGrants() map[string]string {
	raw := os.Getenv(EnvSessionGrants)
	if raw == "" {
		return nil
	}
	var grants map[string]string
	if err := json.Unmarshal([]byte(raw), &grants); err != nil {
		return nil
	}
	return grants
}

func readStore() storeDoc {
	doc := storeDoc{Version: storeVersion, Files: map[string]storeEntry{}}
	path, err := StorePath()
	if err != nil {
		return doc
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return doc
	}
	var loaded storeDoc
	// A store that does not parse approves nothing. Failing closed costs the
	// user one more prompt; failing open would apply every project file.
	if err := json.Unmarshal(data, &loaded); err != nil || loaded.Files == nil {
		return doc
	}
	loaded.Version = storeVersion
	return loaded
}

func writeStore(doc storeDoc) error {
	path, err := StorePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding trust store: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), storeFileName+".*")
	if err != nil {
		return fmt.Errorf("writing trust store: %w", err)
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(append(data, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("writing trust store: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("writing trust store: %w", err)
	}
	return nil
}

// Allowed reports whether the project file at path may be applied: it is one
// of the user's own files, the override is set, or its current content is the
// content the user approved. A file that cannot be read is not allowed.
//
// A refused file is remembered so the caller can tell the user what was left
// out; see Skipped.
func Allowed(path string) bool {
	abs, err := canonical(path)
	if err != nil {
		return false
	}
	if isGlobal(abs) || trustAll() {
		return true
	}
	sum, err := Hash(abs)
	if err != nil {
		return false
	}
	if sessionGrants()[abs] == sum {
		return true
	}
	if readStore().Files[abs].SHA256 == sum {
		return true
	}
	mu.Lock()
	skipped[abs] = struct{}{}
	mu.Unlock()
	return false
}

// Skipped lists the files Allowed has refused in this process, sorted.
func Skipped() []string {
	mu.Lock()
	defer mu.Unlock()
	out := make([]string, 0, len(skipped))
	for p := range skipped {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func clearSkipped(paths []string) {
	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		delete(skipped, p)
	}
}

// Discover returns the guarded project files a pi run started in cwd would
// read, walking up the tree the way the loaders do. Each kind is searched for
// on its own, because the loaders do the same: a .env beside the repository
// root and an mcp.json two directories down are both in effect. The user's own
// files in ~/.pi-go are not project files and are left out.
func Discover(cwd string) []File {
	start, err := canonical(cwd)
	if err != nil {
		return nil
	}
	var files []File
	for _, rel := range GuardedFiles {
		path := nearest(start, rel)
		if path == "" {
			continue
		}
		if path, err = canonical(path); err != nil || isGlobal(path) {
			continue
		}
		sum, err := Hash(path)
		if err != nil {
			continue
		}
		files = append(files, File{Path: path, SHA256: sum})
	}
	return files
}

func nearest(dir, rel string) string {
	for {
		candidate := filepath.Join(dir, rel)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// Pending returns the files from Discover that Allowed would refuse, without
// recording them as skipped: it is the question "is there anything to ask the
// user about?".
func Pending(cwd string) []File {
	if trustAll() {
		return nil
	}
	grants := sessionGrants()
	stored := readStore().Files
	var pending []File
	for _, f := range Discover(cwd) {
		if grants[f.Path] == f.SHA256 || stored[f.Path].SHA256 == f.SHA256 {
			continue
		}
		pending = append(pending, f)
	}
	return pending
}

// Grant records the user's lasting approval of each file's current content.
func Grant(files []File) error {
	if len(files) == 0 {
		return nil
	}
	doc := readStore()
	now := time.Now().UTC().Truncate(time.Second)
	paths := make([]string, 0, len(files))
	for _, f := range files {
		doc.Files[f.Path] = storeEntry{SHA256: f.SHA256, TrustedAt: now}
		paths = append(paths, f.Path)
	}
	if err := writeStore(doc); err != nil {
		return err
	}
	clearSkipped(paths)
	return nil
}

// GrantSession approves each file's current content for this process and the
// pi processes it starts, and writes nothing to disk.
func GrantSession(files []File) error {
	if len(files) == 0 {
		return nil
	}
	grants := sessionGrants()
	if grants == nil {
		grants = map[string]string{}
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		grants[f.Path] = f.SHA256
		paths = append(paths, f.Path)
	}
	data, err := json.Marshal(grants)
	if err != nil {
		return fmt.Errorf("encoding session approvals: %w", err)
	}
	if err := os.Setenv(EnvSessionGrants, string(data)); err != nil {
		return fmt.Errorf("recording session approvals: %w", err)
	}
	clearSkipped(paths)
	return nil
}

// Revoke removes the lasting approval of each path and reports how many
// entries were removed.
func Revoke(paths []string) (int, error) {
	doc := readStore()
	removed := 0
	for _, p := range paths {
		abs, err := canonical(p)
		if err != nil {
			continue
		}
		if _, ok := doc.Files[abs]; ok {
			delete(doc.Files, abs)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}
	return removed, writeStore(doc)
}

// Regrant re-approves path after pi itself rewrote it, when wasTrusted says the
// content it replaced was approved (or the file did not exist, so there was
// nothing a repository could have supplied). Without it a `pi mcp add
// --project` would turn the user's own edit into a prompt on the next start.
func Regrant(path string, wasTrusted bool) error {
	if !wasTrusted {
		return nil
	}
	abs, err := canonical(path)
	if err != nil {
		return err
	}
	if isGlobal(abs) {
		return nil
	}
	sum, err := Hash(abs)
	if err != nil {
		return err
	}
	return Grant([]File{{Path: abs, SHA256: sum}})
}

// WouldAllow is Allowed without the side effect of recording a refusal, and
// with a missing file counted as allowed: it answers "was this path free of
// unapproved content?" for a caller about to write it.
func WouldAllow(path string) bool {
	abs, err := canonical(path)
	if err != nil {
		return false
	}
	if isGlobal(abs) || trustAll() {
		return true
	}
	sum, err := Hash(abs)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return sessionGrants()[abs] == sum || readStore().Files[abs].SHA256 == sum
}

// Entries lists the stored approvals, sorted by path, for display.
func Entries() []File {
	doc := readStore()
	out := make([]File, 0, len(doc.Files))
	for p, e := range doc.Files {
		out = append(out, File{Path: p, SHA256: e.SHA256})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
