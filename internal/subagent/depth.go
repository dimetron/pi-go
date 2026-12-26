package subagent

import (
	"os"
	"strconv"
)

// Environment variables that bound how deeply subagents may nest.
const (
	// EnvDepth is how many subagent levels sit above this process. The parent
	// sets it to its own depth plus one for every child (see ChildEnv); an
	// interactive session has none, which reads as 0.
	EnvDepth = "PI_SUBAGENT_DEPTH"
	// EnvMaxDepth overrides DefaultMaxDepth.
	EnvMaxDepth = "PI_SUBAGENT_MAX_DEPTH"
)

// DefaultMaxDepth is how many levels of subagent may exist below the top
// session. At 1 the top session can spawn, and its children cannot.
const DefaultMaxDepth = 1

// Depth returns this process's subagent depth, 0 for a top-level session.
// Unparseable or negative values read as 0.
func Depth() int { return envNonNeg(EnvDepth, 0) }

// MaxDepth returns the nesting limit. A value that is unset or unparseable
// falls back to DefaultMaxDepth; 0 is valid and disables spawning entirely.
func MaxDepth() int { return envNonNeg(EnvMaxDepth, DefaultMaxDepth) }

// CanSpawn reports whether this process may register the subagent tool. A
// child at the limit never sees the tool, so a prompt cannot talk it into
// fanning out.
func CanSpawn() bool { return Depth() < MaxDepth() }

func envNonNeg(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n
}
