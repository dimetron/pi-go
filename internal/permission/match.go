package permission

import (
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// compiled is a rule ready to match.
type compiled struct {
	Rule
	segs []string // path pattern split on "/", for path subjects
}

// compile prepares a rule. The path form is built lazily per subject kind: a
// rule is compiled for paths always, because whether the subject is a path
// depends on the tool, not on the rule.
func (p *Policy) compile(r Rule) compiled {
	c := compiled{Rule: r}
	if r.Match != "" {
		c.segs = p.pathPattern(r.Match)
	}
	return c
}

func hasMeta(s string) bool { return strings.ContainsAny(s, `*?[\`) }

// pathPattern turns a match into segments comparable with a canonical path
// subject: anchored to the working directory unless absolute, "~" or "**…",
// its literal leading directories symlink-resolved, case folded as needed.
func (p *Policy) pathPattern(pat string) []string {
	pat = expandHome(pat)
	if runtime.GOOS == "windows" {
		pat = strings.ReplaceAll(pat, `\`, "/")
	}
	floating := strings.HasPrefix(pat, "**")
	if !floating && !filepath.IsAbs(pat) && !strings.HasPrefix(pat, "/") {
		pat = filepath.ToSlash(p.cwd) + "/" + pat
	}
	segs := strings.Split(pat, "/")
	if !floating {
		// Resolve the leading segments that are plain names.
		n := 0
		for n < len(segs) && !hasMeta(segs[n]) {
			n++
		}
		if n > 1 {
			lit := filepath.FromSlash(strings.Join(segs[:n], "/"))
			resolved := filepath.ToSlash(resolveSymlinks(filepath.Clean(lit)))
			segs = append(strings.Split(resolved, "/"), segs[n:]...)
		}
	}
	for i := range segs {
		segs[i] = p.fold(segs[i])
	}
	return segs
}

// matches reports whether the rule covers one subject.
func (c compiled) matches(sub string, isPath bool) bool {
	if c.Match == "" {
		return true
	}
	if isPath {
		return matchSegs(c.segs, strings.Split(sub, "/"))
	}
	return wildMatch(c.Match, sub)
}

// matchSegs matches pattern segments against subject segments. "**" matches
// any number of segments; a pattern used up first covers everything beneath.
func matchSegs(pat, sub []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(sub); i++ {
				if matchSegs(pat[1:], sub[i:]) {
					return true
				}
			}
			return false
		}
		if len(sub) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], sub[0]); err != nil || !ok {
			return false
		}
		pat, sub = pat[1:], sub[1:]
	}
	return true
}

// wildMatch matches s against pat where "*" is any run of characters (also
// "/" and spaces), "?" one character and "\x" the literal x.
func wildMatch(pat, s string) bool {
	p, t := []rune(pat), []rune(s)
	pi, ti := 0, 0
	star, mark := -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ti
			pi++
			continue
		case pi < len(p) && p[pi] == '?':
			pi++
			ti++
			continue
		case pi < len(p) && p[pi] == '\\' && pi+1 < len(p):
			if p[pi+1] == t[ti] {
				pi += 2
				ti++
				continue
			}
		case pi < len(p) && p[pi] == t[ti]:
			pi++
			ti++
			continue
		}
		if star < 0 {
			return false
		}
		mark++
		pi, ti = star+1, mark
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// escapeWild makes s match only itself in wildMatch.
func escapeWild(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '*' || r == '?' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// escapePath makes a canonical path match only itself as a path pattern.
func escapePath(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[':
			b.WriteString("[" + string(r) + "]")
		case '\\':
			b.WriteString(`[\\]`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
