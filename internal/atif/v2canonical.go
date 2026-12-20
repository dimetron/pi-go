package atif

// Canonical action overlays.
//
// ATIF v2.0 lets a writer attach a harness-agnostic description to an action
// beside its raw name and arguments, so an evaluator can ask "which shell
// commands ran" without knowing that pi-go calls the tool "bash" and another
// harness calls it "exec_command". The kinds and their fields are the
// normative catalog in spec/v2.0/references/canonical-actions.md.
//
// A tool with no entry here simply has no overlay; its raw call is still
// recorded in full.

// Canonical kinds pi-go's tools map to.
const (
	canonShell      = "shell_command"
	canonFileRead   = "file_read"
	canonFileWrite  = "file_write"
	canonFileSearch = "file_search"
	canonFileList   = "file_list"
	canonSearch     = "search"
	canonSubagent   = "subagent"
	canonMulti      = "multi"
)

// canonicalCall returns the overlay for a tool call, or nil when the tool has
// no canonical kind or the call lacks the field that kind requires.
func canonicalCall(name string, args map[string]any) map[string]any {
	switch name {
	case "bash":
		return canonicalShellCall(args)
	case "read":
		return canonicalReadCall(args)
	case "write":
		return canonicalWriteCall(args, "create")
	case "edit":
		return canonicalWriteCall(args, "edit")
	case "grep", "ripgrep":
		// The search tool registers under either name depending on whether rg
		// is installed on the host.
		return canonicalGrepCall(args)
	case "find":
		return kind(canonFileList, map[string]any{
			"directory":    stringOr(args, "path", "."),
			"glob_pattern": str(args, "pattern"),
			"recurse":      true,
		})
	case "ls":
		return kind(canonFileList, map[string]any{"directory": stringOr(args, "path", ".")})
	case "tree":
		return kind(canonFileList, map[string]any{"directory": stringOr(args, "path", "."), "recurse": true})
	case "web_search":
		if q := str(args, "query"); q != "" {
			return kind(canonSearch, map[string]any{"query": q, "source": "web"})
		}
	case "subagent":
		return canonicalSubagentCall(args)
	}
	return nil
}

// canonicalResult returns the part of the overlay only the tool's result can
// supply. Consolidate merges it into the overlay the call produced.
func canonicalResult(name string, resp map[string]any) map[string]any {
	switch name {
	case "bash":
		if code, ok := integer(resp, "exit_code"); ok {
			return map[string]any{canonShell: map[string]any{"exit_code": code}}
		}
	case "subagent":
		return canonicalSubagentResult(resp)
	}
	return nil
}

func canonicalShellCall(args map[string]any) map[string]any {
	cmd := str(args, "command")
	if cmd == "" {
		return nil
	}
	fields := map[string]any{"command": cmd}
	if timeout, ok := integer(args, "timeout"); ok && timeout > 0 {
		fields["timeout_sec"] = timeout
	}
	return map[string]any{canonShell: fields}
}

func canonicalReadCall(args map[string]any) map[string]any {
	path := str(args, "file_path")
	if path == "" {
		return nil
	}
	fields := map[string]any{"path": path}
	// The read tool takes a 1-based offset and a line count; ATIF wants a
	// 1-based inclusive range.
	offset, hasOffset := integer(args, "offset")
	limit, hasLimit := integer(args, "limit")
	if hasOffset && offset > 0 {
		fields["line_start"] = offset
	}
	if hasLimit && limit > 0 {
		start := max(offset, 1)
		fields["line_start"] = start
		fields["line_end"] = start + limit - 1
	}
	return map[string]any{canonFileRead: fields}
}

func canonicalWriteCall(args map[string]any, operation string) map[string]any {
	path := str(args, "file_path")
	if path == "" {
		return nil
	}
	return map[string]any{canonFileWrite: map[string]any{"path": path, "operation": operation}}
}

func canonicalGrepCall(args map[string]any) map[string]any {
	pattern := str(args, "pattern")
	if pattern == "" {
		return nil
	}
	fields := map[string]any{"query": pattern}
	if dir := str(args, "path"); dir != "" {
		fields["directory"] = dir
	}
	return map[string]any{canonFileSearch: fields}
}

// canonicalSubagentCall covers the subagent tool's three modes: one agent, a
// parallel batch ("tasks") and a sequential pipeline ("chain"). The batch
// modes become a "multi" of subagent actions, in order.
func canonicalSubagentCall(args map[string]any) map[string]any {
	if list := subagentItems(args); len(list) > 0 {
		actions := make([]any, 0, len(list))
		for _, item := range list {
			actions = append(actions, map[string]any{canonSubagent: subagentFields(item)})
		}
		return map[string]any{canonMulti: map[string]any{"actions": actions}}
	}
	fields := subagentFields(args)
	if len(fields) == 0 {
		return nil
	}
	return map[string]any{canonSubagent: fields}
}

func subagentItems(args map[string]any) []map[string]any {
	for _, key := range []string{"tasks", "chain"} {
		raw, ok := args[key].([]any)
		if !ok {
			continue
		}
		items := make([]map[string]any, 0, len(raw))
		for _, r := range raw {
			if m, ok := r.(map[string]any); ok {
				items = append(items, m)
			}
		}
		if len(items) > 0 {
			return items
		}
	}
	return nil
}

func subagentFields(item map[string]any) map[string]any {
	fields := make(map[string]any, 2)
	if agent := str(item, "agent"); agent != "" {
		fields["agent_name"] = agent
	}
	if task := str(item, "task"); task != "" {
		fields["prompt"] = task
	}
	return fields
}

// canonicalSubagentResult links a subagent call to the trajectories its
// children wrote. A child's trajectory_id is its session ID.
func canonicalSubagentResult(resp map[string]any) map[string]any {
	results, ok := resp["results"].([]any)
	if !ok || len(results) == 0 {
		return nil
	}
	links := make([]map[string]any, 0, len(results))
	linked := false
	for _, r := range results {
		fields := map[string]any{}
		if m, ok := r.(map[string]any); ok {
			if id := str(m, "session_id"); id != "" {
				fields["trajectory_id"] = id
				linked = true
			}
		}
		links = append(links, map[string]any{canonSubagent: fields})
	}
	if !linked {
		return nil
	}
	if len(links) == 1 {
		return links[0]
	}
	actions := make([]any, len(links))
	for i, link := range links {
		actions[i] = link
	}
	return map[string]any{canonMulti: map[string]any{"actions": actions}}
}

// kind builds a single-kind overlay, dropping empty string fields.
func kind(name string, fields map[string]any) map[string]any {
	for k, v := range fields {
		if s, ok := v.(string); ok && s == "" {
			delete(fields, k)
		}
	}
	return map[string]any{name: fields}
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func stringOr(m map[string]any, key, fallback string) string {
	if s := str(m, key); s != "" {
		return s
	}
	return fallback
}

// integer reads a whole number from a decoded JSON map, where it may be a
// float64 (decoded from JSON) or a Go integer (built in process).
func integer(m map[string]any, key string) (int, bool) {
	switch v := m[key].(type) {
	case float64:
		if v != float64(int(v)) {
			return 0, false
		}
		return int(v), true
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	}
	return 0, false
}

// mergeCanonical folds a result's overlay into the call's. Nested maps merge
// key by key and equal-length lists merge element by element, so a "multi"
// result lines up with the "multi" call it answers; anything else is replaced.
func mergeCanonical(dst, src map[string]any) map[string]any {
	if dst == nil {
		return src
	}
	for k, v := range src {
		dst[k] = mergeValue(dst[k], v)
	}
	return dst
}

func mergeValue(old, update any) any {
	switch u := update.(type) {
	case map[string]any:
		if o, ok := old.(map[string]any); ok {
			return mergeCanonical(o, u)
		}
	case []any:
		if o, ok := old.([]any); ok && len(o) == len(u) {
			for i := range u {
				o[i] = mergeValue(o[i], u[i])
			}
			return o
		}
	}
	return update
}
