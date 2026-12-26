package tools

import (
	"strings"

	"google.golang.org/adk/v2/tool"
)

// AllowNone is the allow-list entry that means "no tools at all". An empty
// list cannot say that: empty is how an agent definition without a tools line
// reads, and that means every tool.
const AllowNone = "none"

// SearchToolName is the name the content-search tool registers under on this
// host: "ripgrep" where rg is installed, "grep" otherwise.
func SearchToolName() string {
	if rgAvailable {
		return "ripgrep"
	}
	return "grep"
}

// impliedTools are the tools that come with another one. An agent definition
// says "bash"; the companions that only manage what bash started are not
// something its author should have to know about. Likewise "grep" names the
// search tool whatever it registers as here.
func impliedTools(name string) []string {
	switch name {
	case "grep", "ripgrep":
		return []string{SearchToolName()}
	case "bash":
		return []string{"bash_kill", "bash_wait"}
	}
	return nil
}

// ToolAllowlist is a parsed allow-list: exact names plus "prefix*" patterns.
type ToolAllowlist struct {
	names    map[string]bool
	prefixes []string
}

// ParseToolAllowlist parses a comma-separated allow-list such as
// "read, grep, lsp-*". ok is false when the list is empty, meaning there is no
// restriction. "none" (or "[]", the YAML spelling) yields a list that allows
// nothing.
func ParseToolAllowlist(raw string) (list ToolAllowlist, ok bool) {
	list.names = map[string]bool{}
	for _, field := range strings.Split(raw, ",") {
		name := strings.TrimSpace(field)
		switch {
		case name == "":
			continue
		case name == AllowNone || name == "[]":
			ok = true
		case strings.HasSuffix(name, "*"):
			list.prefixes = append(list.prefixes, strings.TrimSuffix(name, "*"))
			ok = true
		default:
			list.names[name] = true
			for _, implied := range impliedTools(name) {
				list.names[implied] = true
			}
			ok = true
		}
	}
	return list, ok
}

// Allows reports whether the tool name is on the list.
func (l ToolAllowlist) Allows(name string) bool {
	if l.names[name] {
		return true
	}
	for _, p := range l.prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// FilterTools returns the tools the list allows, in their original order.
func FilterTools(all []tool.Tool, list ToolAllowlist) []tool.Tool {
	kept := make([]tool.Tool, 0, len(all))
	for _, t := range all {
		if list.Allows(t.Name()) {
			kept = append(kept, t)
		}
	}
	return kept
}
