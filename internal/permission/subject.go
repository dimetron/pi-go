package permission

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// toolInfo says which class a built-in tool belongs to and how to find the
// string a rule's match is compared with.
type toolInfo struct {
	class   Class
	arg     string // argument holding the subject
	isPath  bool   // subject is a file path
	cwdWhen bool   // an absent path means the working directory
}

// builtins lists the tools whose effect is known. A tool not listed here
// (MCP tools, plugins) belongs to no class, so only a rule naming it applies.
var builtins = map[string]toolInfo{
	"read":            {FSRead, "file_path", true, true},
	"read_image":      {FSRead, "file_path", true, true},
	"ls":              {FSRead, "path", true, true},
	"tree":            {FSRead, "path", true, true},
	"find":            {FSRead, "path", true, true},
	"grep":            {FSRead, "path", true, true},
	"ripgrep":         {FSRead, "path", true, true},
	"git-file-diff":   {FSRead, "file", true, true},
	"git-hunk":        {FSRead, "file", true, true},
	"lsp-diagnostics": {FSRead, "file", true, true},
	"lsp-definition":  {FSRead, "file", true, true},
	"lsp-references":  {FSRead, "file", true, true},
	"lsp-hover":       {FSRead, "file", true, true},
	"lsp-symbols":     {FSRead, "file", true, true},
	"lsp-code-action": {FSRead, "file", true, true},
	"write":           {FSWrite, "file_path", true, true},
	"edit":            {FSWrite, "file_path", true, true},
	"bash":            {Exec, "command", false, false},
	"web_search":      {Net, "query", false, false},
	"fetch_docs":      {Net, "url", false, false},
	"subagent":        {Subagent, "agent", false, false},
}

// classOf returns the class of a tool, or "" when it has none.
func classOf(name string) Class { return builtins[name].class }

// subjects returns the strings a rule's match may be compared with, and
// whether they are paths. An exec call yields the whole command plus each
// command of a compound line, so "git push*" also catches
// "git status && git push".
func (p *Policy) subjects(name string, args map[string]any) (subs []string, isPath bool, err error) {
	info, ok := builtins[name]
	if !ok {
		return []string{""}, false, nil
	}
	var s string
	if v, present := args[info.arg]; present && v != nil {
		str, isStr := v.(string)
		if !isStr {
			return nil, false, fmt.Errorf("argument %q of %s is not a string", info.arg, name)
		}
		s = str
	}
	if info.isPath {
		if s == "" {
			if !info.cwdWhen {
				return []string{""}, true, nil
			}
			s = "."
		}
		return []string{p.canonPath(s)}, true, nil
	}
	if info.class == Exec {
		return append([]string{s}, splitCommands(s)...), false, nil
	}
	return []string{s}, false, nil
}

// splitCommands cuts a shell line at its control operators. It does not parse
// quoting: cutting inside a quoted string only adds candidates to match.
func splitCommands(line string) []string {
	f := func(r rune) bool {
		return r == ';' || r == '|' || r == '&' || r == '\n' || r == '(' || r == ')' || r == '`'
	}
	var out []string
	for _, part := range strings.FieldsFunc(line, f) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// canonPath makes p absolute against the policy's working directory, cleans
// it, resolves symlinks (the existing directory part when the file is not
// there yet) and returns it with "/" separators, folded to lower case on a
// case-insensitive filesystem.
func (p *Policy) canonPath(raw string) string {
	raw = expandHome(raw)
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(p.cwd, raw)
	}
	return p.fold(filepath.ToSlash(resolveSymlinks(filepath.Clean(raw))))
}

func (p *Policy) fold(s string) string {
	if p.foldCase {
		return strings.ToLower(s)
	}
	return s
}

func expandHome(s string) string {
	if s == "~" || strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, s[1:])
		}
	}
	return s
}

// resolveSymlinks follows symlinks in abs. When the path does not exist, the
// longest existing ancestor is resolved and the missing tail appended, so a
// file about to be created under a symlinked directory is judged by where it
// will really land.
func resolveSymlinks(abs string) string {
	var tail []string
	cur := abs
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return filepath.Clean(r)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// foldDefault is true where the platform's usual filesystem ignores case.
func foldDefault() bool { return runtime.GOOS == "darwin" || runtime.GOOS == "windows" }
