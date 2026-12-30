package tools

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// ExtraDirOption configures a directory added with Sandbox.AddExtraDir.
type ExtraDirOption func(*extraDirConfig)

type extraDirConfig struct {
	protected [][]string // each entry is one pattern split into path components
}

// WithProtected marks paths inside the extra directory as off limits to every
// sandbox operation. A pattern is relative to the extra directory and written
// with "/" separators; it matches that path and anything beneath it. Each
// component may use path.Match globbing ("*", "?", "[...]") and never spans a
// separator, so "*_auth.json" covers top-level files only and "mcp-oauth" covers
// the whole directory.
//
// Matching is case-insensitive on every platform: macOS and Windows resolve
// ".ENV" to ".env", and refusing the spelling on Linux too costs nothing.
func WithProtected(patterns ...string) ExtraDirOption {
	return func(c *extraDirConfig) {
		for _, p := range patterns {
			p = strings.Trim(filepath.ToSlash(p), "/")
			if p == "" {
				continue
			}
			c.protected = append(c.protected, strings.Split(strings.ToLower(p), "/"))
		}
	}
}

// PiHomeProtected lists what the file tools must not touch under ~/.pi-go even
// though that directory is an extra sandbox dir (sessions, logs, skills and
// memory live there too, and stay reachable).
//
// Two kinds of entry: credentials (a prompt-injected model could read them out)
// and configuration pi-go loads and acts on at startup (config.json hooks and
// MCP server commands, the plugin registry, the trust store, the saved permission answers). Editing the
// second kind is persistent code execution on the next launch. The trailing "*"
// on .env, config.json and mcp.json also covers the .bak copies pi-go writes
// beside them, which hold the same secrets.
//
// sessions/*/checkpoint is a leftover: pi-go no longer writes checkpoint
// stores, but the snapshots of users who upgraded are still on disk, and they
// hold untracked files (a secret that was never gitignored included) from
// every project that session ran in. Nothing reads them, so nothing should be
// able to open them either. Drop the entry once no such directory can remain.
func PiHomeProtected() []string {
	return []string{
		".env*",
		"config.json*",
		"mcp.json*",
		"mcp-oauth",
		"trust.json*",
		"permissions.json*",
		"auth.json*",
		"*_auth.json*",
		"plugins/installed.json*",
		"sigstore",
		"sessions/*/checkpoint",
	}
}

// canonicalComponent folds the Windows spellings that name the same file —
// trailing dots and spaces, and an NTFS alternate data stream suffix — so
// "config.json.", "config.json " and "config.json::$DATA" are matched as
// "config.json".
func canonicalComponent(c string) string {
	c = strings.ToLower(c)
	if runtime.GOOS == "windows" {
		if i := strings.IndexByte(c, ':'); i >= 0 {
			c = c[:i]
		}
		c = strings.TrimRight(c, ". ")
	}
	return c
}

func matchProtected(patterns [][]string, rel string) bool {
	if rel == "." || rel == "" {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i := range parts {
		parts[i] = canonicalComponent(parts[i])
	}
	for _, pat := range patterns {
		if len(parts) < len(pat) {
			continue
		}
		ok := true
		for i, p := range pat {
			if m, err := path.Match(p, parts[i]); err != nil || !m {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// canonicalRel resolves symlinks in rel using root, so a link inside an extra
// dir that points at a protected file is judged by where it ends up. os.Root
// already refuses links that leave the root; this follows the ones that stay.
// The final component is resolved too (Stat/Lstat would otherwise report on the
// link while a read would follow it). Components that do not exist are kept
// as written, so creating a new protected file is caught lexically.
func canonicalRel(root *os.Root, rel string) string {
	const maxHops = 40
	cur := filepath.ToSlash(filepath.Clean(rel))
	hops := 0
restart:
	parts := strings.Split(cur, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(prefix)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		hops++
		if hops > maxHops {
			return cur
		}
		target, err := root.Readlink(prefix)
		if err != nil {
			return cur
		}
		target = filepath.ToSlash(target)
		var next string
		if strings.HasPrefix(target, "/") || filepath.IsAbs(target) {
			// An absolute target cannot be expressed relative to root here;
			// os.Root rejects it when the operation runs.
			return cur
		}
		dir := ""
		if i > 0 {
			dir = strings.Join(parts[:i], "/")
		}
		next = filepath.ToSlash(filepath.Clean(filepath.Join(filepath.FromSlash(dir), filepath.FromSlash(target))))
		if rest := parts[i+1:]; len(rest) > 0 {
			next = next + "/" + strings.Join(rest, "/")
		}
		if next == ".." || strings.HasPrefix(next, "../") {
			return cur
		}
		cur = next
		goto restart
	}
	return cur
}

// checkProtected refuses abs when it lies under an extra dir that protects it.
// root and rel locate the path within whichever root the caller resolved it
// against, so it also catches a protected extra dir reached through the
// primary root (a sandbox rooted at $HOME) or through a symlink.
func (s *Sandbox) checkProtected(name string, root *os.Root, rootDir, rel string) error {
	if !s.anyProtected() {
		return nil
	}
	abs := filepath.Join(rootDir, rel)
	candidates := []string{abs}
	if c := canonicalRel(root, rel); c != filepath.ToSlash(filepath.Clean(rel)) {
		candidates = append(candidates, filepath.Join(rootDir, filepath.FromSlash(c)))
	}
	for i, dir := range s.extraDirs {
		pats := s.extraProtected[i]
		if len(pats) == 0 {
			continue
		}
		for _, cand := range candidates {
			r, err := filepath.Rel(dir, cand)
			if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				continue
			}
			// Resolve again inside the extra root: a link there can hop to a
			// protected sibling.
			rs := []string{r}
			if c := canonicalRel(s.extraRoots[i], r); c != filepath.ToSlash(r) {
				rs = append(rs, c)
			}
			for _, x := range rs {
				if matchProtected(pats, x) {
					return fmt.Errorf("path %q is protected: %s holds credentials or configuration pi-go executes, so file tools cannot access it", name, x)
				}
			}
		}
	}
	return nil
}

// anyProtected keeps the common case — no protected patterns — free of the
// symlink walk checkProtected does.
func (s *Sandbox) anyProtected() bool {
	for _, p := range s.extraProtected {
		if len(p) > 0 {
			return true
		}
	}
	return false
}
