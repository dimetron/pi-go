package permission

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/tool"
)

// Decision is an approver's answer to a question.
type Decision int

// The answers an Approver can give.
const (
	DenyOnce    Decision = iota // refuse this call
	AllowOnce                   // run this call
	AllowAlways                 // run this call and every later call with the same tool and subject
)

// Request describes the call an Approver is asked about.
type Request struct {
	Tool    string
	Class   Class  // "" for a tool outside every class
	Subject string // the path, command, URL or agent the call acts on
	Rule    Rule   // the rule that asked
}

// Approver answers "ask" rules. It is called for one request at a time, even
// when the model issues parallel tool calls, and must return when ctx is
// canceled. An error counts as a refusal.
type Approver interface {
	Approve(ctx context.Context, req Request) (Decision, error)
}

// Options configure a Policy.
type Options struct {
	// Cwd anchors relative paths and relative patterns (the sandbox root).
	Cwd string
	// UserRules come from the user's own config; ProjectRules only from a
	// project config the user has trusted (config.Config.ProjectPermissions).
	UserRules    []Rule
	ProjectRules []Rule
	// Approver answers "ask"; nil means every "ask" becomes a refusal.
	Approver Approver
	// StorePath is where "always" answers persist, normally StorePath().
	// Empty keeps them in memory for the session.
	StorePath string
	// FoldCase forces case-insensitive path matching on or off; nil follows
	// the platform (on for macOS and Windows).
	FoldCase *bool
	// Logf receives diagnostics (never stdout or stderr: the TUI owns them).
	Logf func(format string, args ...any)
}

// Policy evaluates tool calls. It is safe for concurrent use.
type Policy struct {
	cwd      string
	foldCase bool
	approver Approver
	logf     func(string, ...any)

	mu      sync.RWMutex
	stored  []compiled // persisted "always" answers: lowest priority
	user    []compiled
	project []compiled
	store   *store

	sem chan struct{} // one question at a time
}

// New builds a Policy. It fails on a malformed rule, so a typo is seen at
// startup instead of being ignored.
func New(o Options) (*Policy, error) {
	if err := validateAll(o.UserRules, "user"); err != nil {
		return nil, err
	}
	if err := validateAll(o.ProjectRules, "project"); err != nil {
		return nil, err
	}
	cwd := o.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cwd = resolveSymlinks(mustAbs(cwd))
	p := &Policy{
		cwd:      cwd,
		foldCase: foldDefault(),
		approver: o.Approver,
		logf:     o.Logf,
		sem:      make(chan struct{}, 1),
	}
	if o.FoldCase != nil {
		p.foldCase = *o.FoldCase
	}
	if p.logf == nil {
		p.logf = func(string, ...any) {}
	}
	for _, r := range o.UserRules {
		p.user = append(p.user, p.compile(r))
	}
	for _, r := range o.ProjectRules {
		p.project = append(p.project, p.compile(r))
	}
	if o.StorePath != "" {
		p.store = &store{path: o.StorePath}
		rules, err := p.store.load()
		if err != nil {
			// A damaged file grants nothing: the user is simply asked again.
			p.logf("permissions: ignoring %s: %v", o.StorePath, err)
		}
		for _, r := range rules {
			p.stored = append(p.stored, p.compile(r))
		}
	}
	return p, nil
}

func mustAbs(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// Verdict is the outcome of evaluating one call.
type Verdict struct {
	Action Action
	Rule   Rule   // the deciding rule; zero when no rule matched
	Source string // "user", "project", "saved" or "" for the default
	// Subject is the string the rule was matched against (a path is case-folded
	// on macOS and Windows). Display is the same subject as the user knows it,
	// for messages and questions.
	Subject string
	Display string
}

// Evaluate applies the rules to a call without asking anyone.
func (p *Policy) Evaluate(toolName string, args map[string]any) (Verdict, error) {
	vs, err := p.verdicts(toolName, args)
	if err != nil {
		return Verdict{}, err
	}
	worst := vs[0]
	for _, v := range vs[1:] {
		if severity(v.Action) > severity(worst.Action) {
			worst = v
		}
	}
	return worst, nil
}

// verdicts judges every subject of a call (never empty): each agent of a
// batch, each command of a compound line. When the whole line is itself in
// question, or was already answered "always", that one answer covers its parts,
// so only the line's verdict and any deny are returned.
func (p *Policy) verdicts(toolName string, args map[string]any) ([]Verdict, error) {
	subs, isPath, err := p.subjects(toolName, args)
	if err != nil {
		return nil, err
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	vs := make([]Verdict, 0, len(subs))
	for _, s := range subs {
		v := p.evalOne(toolName, s, isPath)
		v.Display = s
		if isPath && s != "" {
			v.Display = p.displayOf(toolName, args)
		}
		vs = append(vs, v)
	}
	if classOf(toolName) == Exec && (vs[0].Action == Ask || vs[0].Source == sourceSaved) {
		kept := vs[:1]
		for _, v := range vs[1:] {
			if v.Action == Deny {
				kept = append(kept, v)
			}
		}
		vs = kept
	}
	return vs, nil
}

// sourceSaved marks a verdict that comes from a saved "always" answer.
const sourceSaved = "saved"

// displayOf is the path argument of a path tool as the user wrote it, made
// absolute and symlink-resolved but not case-folded.
func (p *Policy) displayOf(toolName string, args map[string]any) string {
	raw, _ := args[builtins[toolName].arg].(string)
	if raw == "" {
		raw = "."
	}
	return p.displayPath(raw)
}

func severity(a Action) int {
	switch a {
	case Deny:
		return 2
	case Ask:
		return 1
	}
	return 0
}

// evalOne: user rules in order, last match wins, and a user deny is final.
// Project rules then override, last match wins. No match allows. A saved
// "always" answer turns an "ask" into "allow" and changes nothing else.
func (p *Policy) evalOne(toolName, subject string, isPath bool) Verdict {
	class := classOf(toolName)
	covers := func(c compiled) bool {
		if c.Tool != "" {
			if c.Tool != toolName {
				return false
			}
		} else if c.EffectClass != class {
			return false
		}
		return c.matches(subject, isPath)
	}
	v := Verdict{Action: Allow, Subject: subject}
	pick := func(list []compiled, source string) bool {
		found := false
		for _, c := range list {
			if covers(c) {
				v.Action, v.Rule, v.Source, found = c.Action, c.Rule, source, true
			}
		}
		return found
	}
	if pick(p.user, "user") && v.Action == Deny {
		return v
	}
	pick(p.project, "project")
	if v.Action == Ask {
		// A saved "always" settles a question; it never lifts a deny.
		for _, c := range p.stored {
			// An answer about a call with no subject (subagent list, say) must
			// not cover calls that have one. An unlisted tool never has one.
			if c.Match == "" && subject != "" {
				continue
			}
			if covers(c) {
				return Verdict{Action: Allow, Rule: c.Rule, Source: sourceSaved, Subject: subject}
			}
		}
	}
	return v
}

// Check returns "" when the call may run, or the reason it may not. An "ask"
// verdict goes to the approver: one question at a time, so parallel calls do
// not stack prompts, and a call waiting its turn is refused if ctx ends. A call
// with several subjects in question (a batch of agents) is asked about each.
func (p *Policy) Check(ctx context.Context, toolName string, args map[string]any) string {
	v, err := p.Evaluate(toolName, args)
	if err != nil {
		return "permission denied: " + err.Error()
	}
	switch v.Action {
	case Allow:
		return ""
	case Deny:
		return denyReason(toolName, v)
	}
	if p.approver == nil {
		return fmt.Sprintf("permission denied: %s needs approval (rule %s) and no approver is available", describe(toolName, v), ruleText(v.Rule))
	}
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return "permission denied: canceled while waiting for approval"
	}
	// An earlier question may have been answered "always", or rules may have
	// changed, while this call waited.
	vs, err := p.verdicts(toolName, args)
	if err != nil {
		return "permission denied: " + err.Error()
	}
	for _, v := range vs {
		if v.Action == Deny {
			return denyReason(toolName, v)
		}
	}
	asked := map[string]bool{}
	for _, v := range vs {
		if v.Action != Ask || asked[v.Subject] {
			continue
		}
		asked[v.Subject] = true
		if reason := p.ask(ctx, toolName, v); reason != "" {
			return reason
		}
	}
	return ""
}

// ask puts one question to the approver. It returns "" when the answer allows
// the call, or the reason it may not run.
func (p *Policy) ask(ctx context.Context, toolName string, v Verdict) string {
	dec, err := p.approver.Approve(ctx, Request{Tool: toolName, Class: classOf(toolName), Subject: v.Display, Rule: v.Rule})
	if err != nil || ctx.Err() != nil {
		return "permission denied: approval was canceled or failed"
	}
	switch dec {
	case AllowOnce:
		return ""
	case AllowAlways:
		if perr := p.remember(toolName, v.Subject); perr != nil {
			p.logf("permissions: could not save answer: %v", perr)
		}
		return ""
	}
	return fmt.Sprintf("permission denied: the user refused %s", describe(toolName, v))
}

func describe(toolName string, v Verdict) string {
	if v.Display == "" {
		return toolName
	}
	return fmt.Sprintf("%s on %q", toolName, v.Display)
}

func ruleText(r Rule) string {
	if r.EffectClass != "" {
		return fmt.Sprintf("%s %q -> %s", r.EffectClass, r.Match, r.Action)
	}
	return fmt.Sprintf("tool %s %q -> %s", r.Tool, r.Match, r.Action)
}

func denyReason(toolName string, v Verdict) string {
	return fmt.Sprintf("permission denied: %s is blocked by a %s rule (%s). Do not retry it; tell the user or choose another approach.", describe(toolName, v), v.Source, ruleText(v.Rule))
}

// remember persists an "always" answer for exactly this tool and subject.
func (p *Policy) remember(toolName, subject string) error {
	m := escapeWild(subject)
	if builtins[toolName].isPath {
		m = escapePath(subject)
	}
	r := Rule{Tool: toolName, Match: m, Action: Allow}
	if subject == "" {
		r.Match = ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stored = append(p.stored, p.compile(r))
	if p.store == nil {
		return nil
	}
	rules := make([]Rule, len(p.stored))
	for i, c := range p.stored {
		rules[i] = c.Rule
	}
	return p.store.save(rules)
}

// BeforeToolCallback returns the ADK callback. On a refusal it returns a
// result map in the error shape the model already sees ({"error", "kind",
// "retryable"}), which stops the tool and tells the model why.
//
// ADK stops the before-tool list at the first callback that returns a result,
// so install this one last (after tracing and user hooks).
//
// A tool that accepts other spellings of its arguments has them normalized
// first (args is changed in place, and the tool runs on the same map), so a
// rule is matched against what the tool will really act on.
func (p *Policy) BeforeToolCallback() llmagent.BeforeToolCallback {
	return func(ctx agent.Context, t tool.Tool, args map[string]any) (map[string]any, error) {
		if n, ok := t.(interface{ NormalizeArgs(map[string]any) }); ok && args != nil {
			n.NormalizeArgs(args)
		}
		if reason := p.Check(ctx, t.Name(), args); reason != "" {
			return map[string]any{"error": reason, "kind": "permission_denied", "retryable": false}, nil
		}
		return nil, nil
	}
}
