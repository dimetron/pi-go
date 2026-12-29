// Package permission decides whether a tool call may run. A rule names an
// effect class (fs-read, fs-write, exec, net, subagent) or a single tool, an
// optional match against the call's subject (the path, command, URL or agent
// the call acts on) and an action: allow, ask or deny.
//
// Rules are a guard against mistakes, not a sandbox: they see only what a tool
// call's arguments say. A bash redirect writes files no fs-write rule sees, and
// ACP or codex subagents run their own tools outside this policy.
package permission

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Action is what a matching rule does.
type Action string

// The actions a rule can take.
const (
	Allow Action = "allow"
	Ask   Action = "ask"
	Deny  Action = "deny"
)

// Class groups tools by what they do.
type Class string

// The effect classes.
const (
	FSRead   Class = "fs-read"
	FSWrite  Class = "fs-write"
	Exec     Class = "exec"
	Net      Class = "net"
	Subagent Class = "subagent"
)

func validClass(c Class) bool {
	switch c {
	case FSRead, FSWrite, Exec, Net, Subagent:
		return true
	}
	return false
}

// Rule is one entry of the "permissions" config key. Exactly one of
// EffectClass and Tool is set. An empty Match matches every call it covers.
type Rule struct {
	EffectClass Class  `json:"effect_class,omitempty"`
	Tool        string `json:"tool,omitempty"`
	Match       string `json:"match,omitempty"`
	Action      Action `json:"action"`
}

// Validate reports a malformed rule.
func (r Rule) Validate() error {
	switch {
	case r.EffectClass != "" && r.Tool != "":
		return fmt.Errorf("permission rule sets both effect_class and tool")
	case r.EffectClass == "" && r.Tool == "":
		return fmt.Errorf("permission rule needs effect_class or tool")
	case r.EffectClass != "" && !validClass(r.EffectClass):
		return fmt.Errorf("permission rule: unknown effect_class %q", r.EffectClass)
	}
	switch r.Action {
	case Allow, Ask, Deny:
	default:
		return fmt.Errorf("permission rule: action must be allow, ask or deny, got %q", r.Action)
	}
	return nil
}

// UnmarshalJSON rejects unknown fields so a typo such as "matches" cannot
// silently turn a narrow rule into a rule that covers every call.
func (r *Rule) UnmarshalJSON(b []byte) error {
	type plain Rule
	var p plain
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("permission rule: %w", err)
	}
	*r = Rule(p)
	return nil
}

func validateAll(rules []Rule, origin string) error {
	for i, r := range rules {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("%s rule %d: %w", origin, i, err)
		}
	}
	return nil
}
