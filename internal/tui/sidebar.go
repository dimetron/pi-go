package tui

import (
	"bufio"
	"cmp"
	"fmt"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"

	"github.com/dimetron/pi-go/internal/extension"
	"github.com/dimetron/pi-go/internal/palace"
	pisession "github.com/dimetron/pi-go/internal/session"
	"github.com/dimetron/pi-go/internal/sop"
	"github.com/dimetron/pi-go/internal/subagent"
	"github.com/dimetron/pi-go/internal/tools"
)

// SidebarWidth is the fixed width of the right sidebar.
//
// It was 18, then 23, and is now 28. Each step was bought with the same argument:
// the columns a too-narrow sidebar wastes are not slack, they are content cut
// short — at 23 a branch named feat/sidebar-toggle rendered as feat/sidebar-…,
// losing exactly the part that says which work is in progress. 28 leaves a
// 19-character branch name whole, which covers the branch names this repo
// actually uses (feat/<topic>, fix/<topic>) without asking the chat for much:
// the panel gives up 5 of 160 columns, and the fold below already handles the
// height this width does not add.
//
// Every consumer reads this constant — mainWidth, the render-integrity test's
// column check — so the whole frame follows from it.
const SidebarWidth = 28

// Small-screen thresholds. The sidebar auto-collapses to its strip below them
// rather than being hidden outright, so the chat gets the columns back while the
// restore control stays on screen.
const (
	// SidebarAutoCollapseWidth is where a frame becomes too narrow to spend
	// SidebarWidth columns on labels: the chat keeps this many columns when the
	// sidebar is expanded, so below it the expanded panel is the thing that is
	// unaffordable.
	//
	// There is no separate floor for *showing* the sidebar. The strip is one
	// column, which every frame that can draw a chat can afford, so the sidebar
	// is never absent — only wide or narrow. A floor here would reintroduce the
	// one-way trip this rule exists to remove.
	SidebarAutoCollapseWidth = 100
	// SidebarAutoCollapseAspect is the width:height ratio below which a frame is
	// portrait. A tall, narrow window — `pi serve` in a phone browser — is the
	// mobile case: a column of short labels costs a quarter of the width and the
	// chat is the only thing being read.
	SidebarAutoCollapseAspect = 1 // width must be at least this many times the height
)

// SidebarStripWidth is the width of the collapsed sidebar: one column, the
// restore glyph alone. Collapsing hands SidebarWidth-1 columns back to the chat
// while leaving something to click, so the panel can be brought back with the
// mouse rather than only by its key.
//
// A collapsed sidebar is never removed entirely. The strip sits inside the rail
// column the chat already has, so it costs the frame nothing to keep — and a
// sidebar that vanished with no control left behind would be a one-way trip on a
// terminal no key could undo.
const SidebarStripWidth = 1

// Sidebar collapse glyphs.
//
// Both are width-safe (Neutral in every width table, one cell): a glyph that
// renders two cells wide would shove the rail and the chat a column left the
// moment the sidebar was collapsed or restored. The restore glyph also has to
// stay distinguishable from the rail track, since in the strip they sit in
// adjacent columns.
const (
	sidebarHideGlyph    = "»" // on the version row: click to collapse
	sidebarRestoreGlyph = "‹" // the collapsed strip: click to expand
)

// SidebarRenderInput provides data needed by the sidebar.
type SidebarRenderInput struct {
	Width        int
	Height       int
	Eyes         string
	Mascot       string // full 3-line mascot face (mutually exclusive with Eyes)
	Mode         string
	ProviderName string
	ModelName    string
	// ThinkingLevel is the configured reasoning effort ("none", "low", "medium",
	// "high", "max"), shown under the model name. Empty hides the row, which is
	// what an unset level means — the provider's own default applies.
	//
	// It is the configured value, not a capability report. Several providers
	// (OpenAI, Azure, Gemini, agentgateway) never receive it, so a level can be
	// displayed on a model that ignores it. Reporting that here would mean
	// duplicating internal/provider.NewLLM's provider switch into the sidebar,
	// which is a worse trade than a row that occasionally describes an unheeded
	// request.
	ThinkingLevel string
	GitBranch     string
	DiffAdded     int
	DiffRemoved   int
	Running       bool
	TokenTracker  TokenTracker
	AppVersion    string
	HostName      string
	FolderName    string
	Messages      []message
	ActiveTool    string
	LoadingItems  map[string]bool
	RunChecklist  []ChecklistStep // steps from plan.md during /run
	RunPhase      string          // current /run phase (empty if not running)
	RunSpec       string          // spec name during /run
	RunCycle      int             // current retry cycle
	RunMaxCycle   int             // max retries
	PlanPhases    []PlanPhase     // PDD phase checklist shown in plan mode; nil/empty = hidden
	Graph         *SOPGraph       // compiled SOP drawn under the stage list; nil = hidden
	// mergePlanGraph draws the plan section as the graph alone rather than as a
	// checklist plus a graph saying the same thing twice. Set by RenderSidebar
	// once it knows the graph will fit.
	mergePlanGraph bool
	MatrixLines    string                   // pre-rendered matrix rain (2 lines)
	StatusLine     string                   // status text shown above matrix
	Orchestrator   *subagent.Orchestrator   // may be nil — for agents section
	Skills         []extension.Skill        // skills section; nil = hidden
	MCPTools       []extension.MCPToolEntry // MCP tools section; nil = hidden
	// Goal is the session's /goal objective, nil when none is set. The loop
	// spends a billed agent turn per cycle, so how far into the budget it has
	// got belongs on screen while it happens rather than in the transcript
	// afterwards.
	Goal          *pisession.Goal
	GoalMaxCycles int                  // resolved loop budget, 0 when no goal
	GoalStopped   bool                 // loop stopped without the goal's status changing (Esc, budget)
	A2AAgents     []A2AAgentEntry      // A2A agents section; nil = hidden
	MemoryStatus  *palace.PalaceStatus // memory palace status; nil = hidden
	Artifacts     []ArtifactEntry      // artifacts section; nil/empty = hidden
	Todos         []tools.TodoItem     // the model's todo list; nil/empty = hidden
	Palette       Palette              // resolved theme palette; zero = dark default
}

// A2AAgentEntry is one row in the A2A Agents sidebar section.
type A2AAgentEntry struct {
	Name string
}

// ArtifactEntry is one row in the Artifacts sidebar section.
// Filename is the ADK artifact key (e.g. "screenshot.png").
// Size is the byte count of the stored part.
// Mime is optional; entries with an "image/*" MIME get a frame icon,
// everything else gets a paperclip.
type ArtifactEntry struct {
	Filename string
	Size     int64
	Mime     string
}

// SOPGraph is the compiled SOP the sidebar draws underneath the stage list:
// the stages in order, the edges between them, and each stage's status. Nil
// hides the diagram.
type SOPGraph struct {
	Order  []string
	Edges  []sop.GraphEdge
	Status map[string]stageStatus
}

// PlanPhase is one PDD phase in the plan-mode sidebar checklist.
type PlanPhase struct {
	Name string // short label, e.g. "Requirements"
	Done bool   // the artifact carries real content, not just a skeleton
}

// phaseArtifacts maps each PDD phase to the spec artifact that marks it complete.
var phaseArtifacts = []struct {
	Name     string
	Artifact string // file or dir name under specDir
}{
	{"Idea", "rough-idea.md"},
	{"Requirements", "requirements.md"},
	{"Research", "research"}, // directory
	{"Design", "design.md"},
	{"Outline", "outline.md"},
	{"Plan", "plan.md"},
	{"Prompt", "PROMPT.md"},
}

// detectPlanPhases inspects each PDD phase artifact under specDir and returns
// the phases in order, with Done set when the artifact carries real content. A
// missing or unreadable specDir degrades gracefully to all-incomplete (no
// crash).
//
// Existence is not enough. createSpecSkeleton writes the skeleton up front — an
// empty research/ directory and a requirements.md holding only its two headings
// — so a "does the file exist" test ticked Requirements and Research before a
// single question had been asked.
func detectPlanPhases(specDir string) []PlanPhase {
	phases := make([]PlanPhase, 0, len(phaseArtifacts))
	for _, pa := range phaseArtifacts {
		phases = append(phases, PlanPhase{
			Name: pa.Name,
			Done: hasSubstance(filepath.Join(specDir, pa.Artifact)),
		})
	}
	return phases
}

// artifactScanLimit bounds how far hasSubstance reads looking for a body line.
// This runs on every frame, so it must not grow with the size of plan.md; a
// real document says something well inside the first few KB.
const artifactScanLimit = 4 << 10

// hasSubstance reports whether a phase artifact holds more than its skeleton: a
// directory with at least one non-empty file in it, or a file with at least one
// line that is neither blank nor a markdown heading.
func hasSubstance(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}

	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return false
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if fi, err := e.Info(); err == nil && fi.Size() > 0 {
				return true
			}
		}
		return false
	}

	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(io.LimitReader(f, artifactScanLimit))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return true
	}
	return false
}

// sidebarStyles bundles the resolved styles the sidebar draws with, derived
// from the active theme's palette. It is built once per frame in RenderSidebar
// and threaded through the section renderers so a light theme actually renders.
type sidebarStyles struct {
	dim     lipgloss.Style
	heading lipgloss.Style
	bg      color.Color
	// per-role foreground styles
	text, subtext, blue, sapphire, yellow, peach, green, red, teal, pink, mauve, overlay, surface lipgloss.Style
}

// newSidebarStyles resolves a sidebarStyles from a palette.
func newSidebarStyles(p Palette) sidebarStyles {
	return sidebarStyles{
		dim:      lipgloss.NewStyle().Foreground(p.Subtext),
		heading:  lipgloss.NewStyle().Foreground(p.Blue).Bold(true),
		bg:       p.Background,
		text:     lipgloss.NewStyle().Foreground(p.Text),
		subtext:  lipgloss.NewStyle().Foreground(p.Subtext),
		blue:     lipgloss.NewStyle().Foreground(p.Blue),
		sapphire: lipgloss.NewStyle().Foreground(p.Sapphire),
		yellow:   lipgloss.NewStyle().Foreground(p.Yellow),
		peach:    lipgloss.NewStyle().Foreground(p.Peach),
		green:    lipgloss.NewStyle().Foreground(p.Green),
		red:      lipgloss.NewStyle().Foreground(p.Red),
		teal:     lipgloss.NewStyle().Foreground(p.Teal),
		pink:     lipgloss.NewStyle().Foreground(p.Pink),
		mauve:    lipgloss.NewStyle().Foreground(p.Mauve),
		overlay:  lipgloss.NewStyle().Foreground(p.Overlay),
		surface:  lipgloss.NewStyle().Foreground(p.Surface),
	}
}

// RenderSidebar renders the right sidebar panel.
//
// The body is a sequence of independent sections, each contributing its own
// lines (nil when hidden); sidebarFrame then pads, clamps and boxes the result
// to the requested width and height.
func RenderSidebar(in SidebarRenderInput) string {
	w := max(in.Width, 10)
	innerW := w - 3 // padding + border

	st := newSidebarStyles(paletteOrDark(in.Palette))

	// Prefer the merged plan view: one section carrying both the progress and
	// the shape. It is tried first and kept only if the whole thing fits, since
	// the checklist alone is what a short panel can still show usefully.
	if in.Graph != nil && len(in.PlanPhases) > 0 {
		merged := in
		merged.mergePlanGraph = true
		if lines := assembleSidebar(merged, innerW, st); fits(lines, in) {
			return sidebarFrame(in, lines, w, st)
		}
	}

	return sidebarFrame(in, assembleSidebar(in, innerW, st), w, st)
}

// fits reports whether lines fit the panel without sidebarFrame clamping them.
func fits(lines []string, in SidebarRenderInput) bool {
	return len(lines) <= sidebarContentHeight(in)
}

// assembleSidebar builds the panel body, folding detail rows when it overflows.
//
// sidebarFrame has to clamp: the content is a flat []string and a taller panel
// would drag the whole frame. Clamping silently was the bug this fold exists to
// prevent — on a short terminal the last sections simply vanished, with nothing on
// screen saying more existed.
//
// So detail is dropped before information is. Every section keeps its heading row;
// what a fold removes is the per-item rows underneath it (skill names, MCP servers,
// A2A agents, memory counters). A heading is the fact that a section has state; the
// item rows are how much. The heading also carries the count, so the folded panel
// still answers "did my skills load" and how many.
//
// The fold is progressive rather than all-or-nothing: sections are folded from the
// bottom up, cheapest-to-lose last, so a panel that needs one row gives up one
// section's detail rather than every section's detail at once.
func assembleSidebar(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	sections := sidebarSections(in, innerW, st)
	if len(flattenSections(sections)) <= sidebarContentHeight(in) {
		return flattenSections(sections)
	}

	foldable := foldableSectionIndexes(in)
	for _, idx := range foldable {
		sections[idx] = foldSection(sections[idx], st)
		if len(flattenSections(sections)) <= sidebarContentHeight(in) {
			break
		}
	}
	return flattenSections(sections)
}

// flattenSections concatenates section slices in order.
func flattenSections(sections [][]string) []string {
	var out []string
	for _, sec := range sections {
		out = append(out, sec...)
	}
	return out
}

// foldSection keeps a section's heading and drops its detail rows, marking the cut
// with a count so the reader can tell a folded section from an empty one.
//
// "Detail row" is defined structurally rather than by a per-section marker: a
// heading is the first line, and every following line that is not the trailing
// blank separator is detail. That keeps every section builder free of fold
// bookkeeping.
func foldSection(sec []string, st sidebarStyles) []string {
	if len(sec) == 0 {
		return sec
	}
	hidden := 0
	for _, line := range sec[1:] {
		if strings.TrimSpace(ansi.Strip(line)) != "" {
			hidden++
		}
	}
	if hidden == 0 {
		return sec // already a single-line section
	}
	// Keep the section's own trailing separator if it had one, so folding does not
	// change the panel's vertical rhythm (I5).
	trailing := ""
	if n := len(sec); n > 1 && strings.TrimSpace(ansi.Strip(sec[n-1])) == "" {
		trailing = sec[n-1]
	}
	// Reset before appending (I4): sec[0] is already styled, and a style left open
	// by the heading would bleed into the marker and then into the panel rule.
	folded := []string{sec[0] + ansi.ResetStyle + st.dim.Render(fmt.Sprintf(" +%d", hidden))}
	if trailing != "" {
		folded = append(folded, trailing)
	}
	return folded
}

// sidebarSectionNames names each section in panel order. The order is behavior:
// identity and repo state sit above the SOP diagram, and the sections below it are
// ambient status.
var sidebarSectionNames = []string{
	"version", "mood", "model", "artifacts", "git", "mode", "todo", "graph",
	"agents", "skills", "memory", "goal", "mcp", "a2a", "loading",
}

// sidebarSections renders one slice per section, in sidebarSectionNames order.
// Keeping them separate (rather than concatenated as they are built) is what lets
// the fold drop one section's detail without touching its neighbors.
func sidebarSections(in SidebarRenderInput, innerW int, st sidebarStyles) [][]string {
	return [][]string{
		sidebarVersionLines(in, innerW, st),
		sidebarMoodLines(in, st),
		sidebarModelLines(in, innerW, st),
		sidebarArtifactLines(in, innerW, st),
		sidebarGitLines(in, innerW, st),
		sidebarModeLines(in, innerW, st),
		sidebarTodoLines(in, innerW, st),
		graphSection(in, 0, innerW, st),
		sidebarAgentLines(in, innerW, st),
		sidebarSkillLines(in, st),
		sidebarMemoryLines(in, st),
		sidebarGoalLines(in, innerW, st),
		sidebarMCPLines(in, innerW, st),
		sidebarA2ALines(in, innerW, st),
		sidebarLoadingLines(in, st),
	}
}

// foldableSectionIndexes is the order in which detail is given up when the panel
// is too short. Bottom-up, and within the tail cheapest-to-lose first.
//
// The rule behind the order: a section whose *count* answers the question can be
// folded safely, and a section whose rows are the point cannot. Skills, MCP and A2A
// answer "how many are loaded" from the heading alone. Memory and Goal lose real
// meaning when folded — a cycle counter and a room breakdown are each one line of
// state — so they are folded later. Artifacts, git, agents and mode are never folded:
// they are the live workflow state the panel exists to show.
func foldableSectionIndexes(in SidebarRenderInput) []int {
	idx := func(name string) int {
		for i, n := range sidebarSectionNames {
			if n == name {
				return i
			}
		}
		return -1
	}
	var order []int
	for _, name := range []string{
		"loading", // transient; the count is the whole message
		"skills",
		"mcp",
		"a2a",
		"mood", // decoration: eyes or mascot face
		"memory",
		"goal",
	} {
		if i := idx(name); i >= 0 {
			order = append(order, i)
		}
	}
	return order
}

// graphSection renders the SOP diagram, or nothing when it will not fit.
//
// All or nothing, on purpose: sidebarFrame clips from the bottom, so a diagram
// that overruns the panel would be cut mid-branch — half a graph, with no sign
// that the rest exists. Dropping it whole leaves the stage list, which always
// fits.
func graphSection(in SidebarRenderInput, used, innerW int, st sidebarStyles) []string {
	if in.Graph == nil || len(in.PlanPhases) > 0 {
		return nil // plan mode draws the graph inside its own section, or not at all
	}
	graph := sidebarGraphLines(in.Graph.Order, in.Graph.Edges, in.Graph.Status, innerW, st)
	if len(graph) == 0 {
		return nil
	}
	if used+len(graph)+1 > sidebarContentHeight(in) {
		return nil
	}
	return append(graph, "")
}

// sidebarContentHeight is how many rows sidebarFrame keeps before it clips. It
// mirrors the frame's own reservation; the two must agree or the fit test above
// is a guess.
func sidebarContentHeight(in SidebarRenderInput) int {
	matrixH, statusH := 0, 0
	if in.MatrixLines != "" {
		matrixH = matrixLines
		statusH = 1
	}
	ruleH := 0
	if in.Height > 0 {
		ruleH = 1
	}
	return max(0, in.Height-matrixH-statusH-ruleH)
}

// sidebarMoodLines renders the mascot face or the eyes at the top of the
// sidebar. The two are mutually exclusive; the mascot wins if both are set.
func sidebarMoodLines(in SidebarRenderInput, st sidebarStyles) []string {
	face := cmp.Or(in.Mascot, in.Eyes)
	if face == "" {
		return nil
	}
	return []string{"", st.sapphire.Render(fmt.Sprintf("  %s", face)), ""}
}

// sidebarContextLines / sidebarOTELLines were removed: the bottom context rule
// is the canonical context gauge (calibrated to the dumb-zone framework) and the
// OTEL indicator adds nothing the user cannot already see via the run status.

// sidebarVersionLines shows the running pi-go build as the first row of the
// panel, so the binary in use is visible without running `pi version` in
// another shell. It is rendered topmost because it qualifies every other
// section: behavior that looks wrong in this session is only diagnosable if
// you know which build produced it.
//
// The row also carries the collapse control, right-aligned. The sidebar is a
// fixed column of short labels, and on a narrow terminal those columns are
// worth more to the chat; the version row is the panel's identity row, which is
// where a reader looks for "what is this panel, and can I put it away".
//
// The glyph goes in the panel's own right-hand padding rather than out of the
// label's budget. innerW excludes that padding (the box pads the row out to its
// width), so aiming the glyph at the row's last cell keeps the whole version
// string visible — truncating the build name to make room for a button would
// cost exactly the diagnostic this row exists to show.
//
// The glyph is drawn unconditionally, even when the version is empty, or the
// control would vanish on precisely the builds that show no version string.
func sidebarVersionLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	const padRight = 3 // the panel's right-hand padding, outside innerW
	rowW := innerW + padRight
	label := ""
	if in.AppVersion != "" {
		label = "pi-go " + in.AppVersion
	}
	// Indent, one gap cell, and the glyph are not the label's to spend.
	label = truncateLabel(label, max(rowW-2-2, 0))
	gap := max(rowW-1-2-runewidth.StringWidth(label), 1)
	return []string{
		st.dim.Render("  " + label + strings.Repeat(" ", gap) + sidebarHideGlyph),
		"",
	}
}

// hitSidebarToggle reports whether a screen coordinate lands on the control that
// collapses or restores the sidebar.
//
// The expanded target is the version row — the whole row, not just the glyph, so
// the control is not one cell wide — because that row is the panel's identity
// row and the natural place to look for "put this away". The collapsed target is
// the strip's full height in its one column, so restoring it does not depend on
// hitting the glyph precisely. Neither can overlap the chat: both require a
// column at or past the chat panel's right edge.
func (m *model) hitSidebarToggle(x, y int) bool {
	sw := m.sidebarWidth()
	if sw == 0 || m.frameRows <= 0 {
		return false
	}
	if x < m.mainWidth() {
		return false
	}
	row := m.frameRow(y)
	if row < 0 {
		return false
	}
	if sw == SidebarStripWidth {
		return row < max(1, m.topSectionRows())
	}
	return row == 0 // the version row, top of the expanded panel
}

// RenderSidebarStrip renders the collapsed sidebar: one column carrying the
// glyph that brings the panel back.
//
// It is a full-height click target rather than a single glyph, so restoring the
// panel does not require hitting one cell on the first row — and it is drawn in
// the same column the sidebar occupied, so the control that restores the panel
// appears where the panel was.
func RenderSidebarStrip(in SidebarRenderInput) string {
	st := newSidebarStyles(paletteOrDark(in.Palette))
	rows := max(in.Height, 1)
	lines := make([]string, rows)
	for i := range lines {
		if i == rows-1 {
			lines[i] = st.surface.Render("─") // meet the panel's closing rule
			continue
		}
		lines[i] = " "
	}
	lines[0] = st.heading.Render(sidebarRestoreGlyph)
	return strings.Join(lines, "\n")
}

// sidebarModelLines shows the active provider, model name and reasoning level.
func sidebarModelLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	lines := []string{st.heading.Render("  Model")}
	if in.ProviderName != "" {
		lines = append(lines, st.text.Render("  "+in.ProviderName))
	}
	if in.ModelName != "" {
		lines = append(lines, st.yellow.
			Render("  "+truncateLabel(in.ModelName, innerW)))
	}
	if level := in.ThinkingLevel; level != "" {
		lines = append(lines, st.subtext.
			Render("  "+truncateLabel("◆ "+level, innerW)))
	}
	return append(lines, "")
}

// sidebarArtifactLines lists stored session artifacts with an icon and size.
func sidebarArtifactLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if len(in.Artifacts) == 0 {
		return nil
	}
	lines := []string{st.peach.Bold(true).
		Render(fmt.Sprintf("  Artifacts [%d]", len(in.Artifacts)))}

	for _, a := range in.Artifacts {
		icon := "📎"
		if strings.HasPrefix(a.Mime, "image/") {
			icon = "🖼"
		}
		// Layout: "  ICON NAME  SIZE" with a 2-space gap before size.
		// Reserve 10 chars for the size column so 2.1 MB lines align, and one
		// spare cell so a truncated name never butts against the size column.
		name := truncateLabel(a.Filename, max(innerW-2-2-10, 6)-1)
		lines = append(lines, st.dim.Render(
			fmt.Sprintf("  %s %s  %s", icon, name, formatBytes(a.Size))))
	}
	return append(lines, "")
}

// sidebarGitLines shows the current branch and the working-tree diff counts.
func sidebarGitLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if in.GitBranch == "" {
		return nil
	}
	// Line 1: "Git" heading + "+N -M" counts.
	gitLine := st.heading.Render("  Git")
	if in.DiffAdded > 0 || in.DiffRemoved > 0 {
		gitLine += " " +
			st.green.Render(fmt.Sprintf("+%d", in.DiffAdded)) +
			st.dim.Render(" ") +
			st.red.Render(fmt.Sprintf("-%d", in.DiffRemoved))
	}

	// Line 2: branch with ⎇ prefix, truncated to fit inner width.
	// Prefix "  ⎇ " is 5 visible cells, plus one spare cell at the right edge.
	branch := truncateLabel(in.GitBranch, max(innerW-5, 4)-1)
	return []string{gitLine, "  " + st.teal.Render("⎇ "+branch), ""}
}

// sidebarModeLines renders the /run checklist while a run is active, and the
// plain mode indicator otherwise.
func sidebarModeLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if len(in.RunChecklist) > 0 && in.RunPhase != "" {
		return append(sidebarRunLines(in, innerW, st), "")
	}

	lines := []string{st.heading.Render("  Mode")}
	mode := cmp.Or(in.Mode, "chat")
	if mode == "plan" {
		lines = append(lines, st.peach.Render("  [plan]"))
	} else {
		lines = append(lines, st.dim.Render("  ["+mode+"]"))
	}
	lines = append(lines, sidebarActivityLines(in, st)...)
	if len(in.PlanPhases) > 0 {
		// Every other section is separated by a blank row; the plan section
		// read as part of the Mode block without one. Both plan renderers close
		// with their own blank, so the section ends there.
		lines = append(lines, "")
		if in.mergePlanGraph && in.Graph != nil {
			return append(lines, sidebarPlanGraphLines(in, innerW, st)...)
		}
		return append(lines, sidebarPlanLines(in, innerW, st)...)
	}
	return append(lines, "")
}

// sidebarRunLines renders the spec name, cycle/phase and step checklist of an
// in-progress /run.
func sidebarRunLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	lines := []string{
		st.heading.Render(truncateLabel(fmt.Sprintf("  Run: %s", in.RunSpec), innerW+2)),
		st.peach.Render(fmt.Sprintf("  cycle %d/%d ∙ %s",
			in.RunCycle, in.RunMaxCycle, in.RunPhase)),
		"",
	}

	doneStyle := st.green
	todoStyle := st.overlay
	for _, step := range in.RunChecklist {
		title := truncateLabel(step.Title, max(innerW-5, 10)) // room for "  [x] " prefix
		if step.Done {
			lines = append(lines, doneStyle.Render("  [x] "+title))
			continue
		}
		lines = append(lines, todoStyle.Render("  [ ] "+title))
	}

	if in.Running {
		lines = append(lines, "")
		lines = append(lines, sidebarActivityLines(in, st)...)
	}
	return lines
}

// sidebarPlanGraphLines renders the plan section as a single view: the compiled
// SOP with each stage's status, headed by the progress the checklist used to
// carry.
//
// The checklist and the diagram were two vocabularies for one thing —
// "Requirements" and "clarify" are the same stage — stacked on top of each
// other, which cost about twenty of the sidebar's rows to say everything twice.
func sidebarPlanGraphLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	graph := sidebarGraphLines(in.Graph.Order, in.Graph.Edges, in.Graph.Status, innerW, st)
	if len(graph) == 0 {
		return nil
	}

	done := 0
	for _, p := range in.PlanPhases {
		if p.Done {
			done++
		}
	}
	progress := fmt.Sprintf("%d/%d", done, len(in.PlanPhases))
	pad := max(1, innerW-len("Plan")-len(progress))
	head := st.heading.Render("  Plan") + strings.Repeat(" ", pad) + st.dim.Render(progress)

	lines := make([]string, 0, len(graph)+3)
	lines = append(lines, head, "")
	lines = append(lines, graph...)
	return append(lines, "")
}

// sidebarPlanLines renders the PDD phase checklist for plan mode. It returns nil
// (hidden) when no PlanPhases are present. The current phase is the first with
// Done == false and is marked with ▶; done phases show [x] in green, future
// phases show [ ] in overlay.
func sidebarPlanLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if len(in.PlanPhases) == 0 {
		return nil
	}
	lines := []string{st.heading.Render("  Plan")}
	current := true
	for _, p := range in.PlanPhases {
		title := truncateLabel(p.Name, max(innerW-5, 10)) // room for "  [x] " prefix
		switch {
		case p.Done:
			lines = append(lines, st.green.Render("  [x] "+title))
		case current:
			lines = append(lines, st.peach.Render("  ▶ "+title))
			current = false
		default:
			lines = append(lines, st.overlay.Render("  [ ] "+title))
		}
	}
	return append(lines, "")
}

// sidebarActivityLines shows the running tool, or a thinking indicator when the
// agent is busy without a named tool. Empty when idle.
func sidebarActivityLines(in SidebarRenderInput, st sidebarStyles) []string {
	if !in.Running {
		return nil
	}
	if in.ActiveTool != "" {
		return []string{st.dim.Render("  ⚡ " + in.ActiveTool)}
	}
	return []string{st.dim.Render("  thinking...")}
}

// sidebarAgentLines lists spawned subagents, running ones first.
func sidebarAgentLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if in.Orchestrator == nil {
		return nil
	}
	agents := in.Orchestrator.List()
	if len(agents) == 0 {
		return nil
	}
	sortAgentsForDisplay(agents)

	lines := []string{agentHeadingStyle(agents, st).Render(fmt.Sprintf("  Agents [%d]", len(agents)))}
	names := agentDisplayNames(agents, innerW)
	for i, a := range agents {
		lines = append(lines, agentRow(a.Status, names[i], st))
	}
	return append(lines, "")
}

// sortAgentsForDisplay orders agents by status (running first), then by start
// time, then by ID so rendering stays stable across frames.
func sortAgentsForDisplay(agents []subagent.AgentStatus) {
	slices.SortFunc(agents, func(a, b subagent.AgentStatus) int {
		if c := cmp.Compare(agentStatusPriority(a.Status), agentStatusPriority(b.Status)); c != 0 {
			return c
		}
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.AgentID, b.AgentID)
	})
}

// agentHeadingStyle colors the Agents heading by the worst status present:
// red if anything failed, orange while any agent runs, green otherwise.
func agentHeadingStyle(agents []subagent.AgentStatus, st sidebarStyles) lipgloss.Style {
	var running, failed int
	for _, a := range agents {
		switch a.Status {
		case "running":
			running++
		case "failed":
			failed++
		}
	}
	style := st.green
	if running > 0 {
		style = st.peach
	}
	if failed > 0 {
		style = st.red
	}
	return style.Bold(true)
}

// agentDisplayNames labels each agent by type, appending an incrementing
// suffix when several agents share a type, truncated to fit the sidebar.
func agentDisplayNames(agents []subagent.AgentStatus, innerW int) []string {
	typeCounts := make(map[string]int)
	for _, a := range agents {
		typeCounts[cmp.Or(a.Type, "agent")]++
	}

	typeSeq := make(map[string]int) // running sequence per type
	names := make([]string, len(agents))
	for i, a := range agents {
		name := cmp.Or(a.Type, "agent")
		if typeCounts[name] > 1 {
			typeSeq[name]++
			name = fmt.Sprintf("%s-%d", name, typeSeq[name])
		}
		names[i] = truncateLabel(name, max(innerW-6, 6)) // room for "  ⚡ " prefix + icon
	}
	return names
}

// agentRow renders one agent line with a status icon and matching color.
func agentRow(status, name string, st sidebarStyles) string {
	switch status {
	case "running":
		return st.peach.Render("  ⚡ " + name)
	case "done":
		return st.green.Render("  ✓ " + name)
	case "failed":
		return st.red.Render("  ✗ " + name)
	case "killed":
		return st.overlay.Render("  ⊘ " + name)
	default:
		return st.dim.Render("  ∙ " + name)
	}
}

// sidebarSkillLines shows how many skills are loaded.
func sidebarSkillLines(in SidebarRenderInput, st sidebarStyles) []string {
	if len(in.Skills) == 0 {
		return nil
	}
	return []string{st.yellow.Bold(true).
		Render(fmt.Sprintf("  Skills [%d]", len(in.Skills))), ""}
}

// sidebarMemoryLines summarizes memory palace state: drawers, model readiness,
// knowledge-graph entities and rooms.
func sidebarMemoryLines(in SidebarRenderInput, st sidebarStyles) []string {
	if in.MemoryStatus == nil {
		return nil
	}
	lines := []string{st.pink.Bold(true).
		Render(fmt.Sprintf("  Memory [%d]", in.MemoryStatus.DrawerCount))}
	if in.MemoryStatus.ModelLoaded {
		lines = append(lines, st.dim.Render("  ⬡ model ready"))
	}
	if in.MemoryStatus.KG != nil {
		lines = append(lines, st.dim.Render(
			fmt.Sprintf("  ⬡ %d entities", in.MemoryStatus.KG.EntityCount)))
	}
	lines = append(lines, st.dim.Render(fmt.Sprintf("  ⬡ %d rooms", in.MemoryStatus.RoomCount)))
	return append(lines, "")
}

// sidebarGoalLines renders the /goal section: the cycle the loop is spending
// against its budget, the objective, and whether the loop is stopped.
//
// It is shown whether or not a turn is running, because an automatic loop that
// keeps starting turns is indistinguishable from an agent stuck repeating itself
// unless the cycle counter is on screen — and the first sign of the difference
// would be the bill.
//
// The state word is not redundant with the goal's status. Esc and the cycle
// budget both leave the goal Active so /goal resume can continue it, so the
// status alone cannot tell a running loop from a stopped one; GoalStopped can.
func sidebarGoalLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if in.Goal == nil {
		return nil
	}

	var heading string
	style := st.pink.Bold(true)
	switch in.Goal.Status {
	case pisession.GoalStatusActive:
		heading = fmt.Sprintf("  Goal [cycle %d/%d]", in.Goal.Cycles, in.GoalMaxCycles)
		if in.GoalStopped {
			heading = fmt.Sprintf("  Goal [%d/%d stopped]", in.Goal.Cycles, in.GoalMaxCycles)
			style = st.overlay.Bold(true)
		}
	case pisession.GoalStatusPaused:
		heading = fmt.Sprintf("  Goal [%d/%d paused]", in.Goal.Cycles, in.GoalMaxCycles)
		style = st.overlay.Bold(true)
	case pisession.GoalStatusComplete:
		heading = fmt.Sprintf("  Goal [done in %d]", in.Goal.Cycles)
		style = st.green.Bold(true)
	default:
		// GoalStatus is a string, so a session written by a newer build can carry
		// a state this one does not know. Showing the objective under a generic
		// heading beats hiding work the user asked for.
		heading = "  Goal"
	}

	lines := []string{style.Render(truncateLabel(heading, innerW))}
	if in.Goal.Objective != "" {
		lines = append(lines, st.dim.Render("  "+truncateLabel(
			strings.Join(strings.Fields(in.Goal.Objective), " "), max(innerW-4, 1))))
	}
	return append(lines, "")
}

// sidebarMCPLines counts MCP tools per server rather than listing every tool,
// keeping the section a fixed handful of rows.
func sidebarMCPLines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if len(in.MCPTools) == 0 {
		return nil
	}
	seenOrder := []string{}
	toolCounts := map[string]int{}
	for _, e := range in.MCPTools {
		if _, ok := toolCounts[e.Server]; !ok {
			seenOrder = append(seenOrder, e.Server)
		}
		toolCounts[e.Server]++
	}

	lines := []string{st.mauve.Bold(true).
		Render(fmt.Sprintf("  MCP Tools [%d]", len(in.MCPTools)))}
	for _, srv := range seenOrder {
		countLabel := fmt.Sprintf(" [%d]", toolCounts[srv])
		srvLabel := truncateLabel(srv, max(innerW-4-len(countLabel), 1))
		lines = append(lines, st.dim.Render("  ⬡ "+srvLabel+countLabel))
	}
	return append(lines, "")
}

// sidebarA2ALines lists configured remote A2A agents, one row per agent.
func sidebarA2ALines(in SidebarRenderInput, innerW int, st sidebarStyles) []string {
	if len(in.A2AAgents) == 0 {
		return nil
	}
	// Blue heading, distinct from MCP's mauve.
	lines := []string{st.blue.Bold(true).
		Render(fmt.Sprintf("  A2A Agents [%d]", len(in.A2AAgents)))}
	for _, a := range in.A2AAgents {
		name := truncateLabel(a.Name, max(innerW-5, 1))
		lines = append(lines, st.dim.Render("  ⬡ "+name))
	}
	return append(lines, "")
}

// sidebarLoadingLines tracks startup subsystems, ticking each off as it loads.
func sidebarLoadingLines(in SidebarRenderInput, st sidebarStyles) []string {
	if in.LoadingItems == nil {
		return nil
	}
	lines := []string{st.heading.Render("  Loading")}
	for _, name := range sortedKeys(in.LoadingItems) {
		if in.LoadingItems[name] {
			lines = append(lines, st.green.Render("  ✓ "+name))
			continue
		}
		lines = append(lines, st.peach.Render("  ◌ "+name+"..."))
	}
	return append(lines, "")
}

// sidebarFrame pads the section lines to fill the panel height, appends the
// token status line and matrix rain when active, closes with the rule, and
// boxes the result at a fixed width.
func sidebarFrame(in SidebarRenderInput, lines []string, w int, st sidebarStyles) string {
	// Reserve rows for the matrix rain and its status separator.
	hasMatrix := in.MatrixLines != ""
	matrixH, statusH := 0, 0
	if hasMatrix {
		matrixH = matrixLines
		statusH = 1
	}
	// The closing rule owns the last row. It carries the panel's rule across the
	// sidebar so the two read as one line spanning the terminal, the way the
	// status bar's does, and it is the one row that is always exactly w cells
	// wide — the block can never measure narrower than the width it was given,
	// however short its content runs.
	ruleH := 0
	if in.Height > 0 {
		ruleH = 1
	}

	contentLines := strings.Split(strings.Join(lines, "\n"), "\n")
	targetH := max(0, in.Height-matrixH-statusH-ruleH)
	// Fill remaining space with subtle dim separators.
	for len(contentLines) < targetH {
		contentLines = append(contentLines, st.dim.Render("  ∙∙∙"))
	}
	if len(contentLines) > targetH {
		contentLines = contentLines[:targetH]
	}

	if hasMatrix {
		statusText := cmp.Or(in.StatusLine, "──── tokens ────")
		if maxStatusW := w - 4; runewidth.StringWidth(statusText) > maxStatusW {
			statusText = runewidth.Truncate(statusText, maxStatusW-1, "─")
		}
		contentLines = append(contentLines, st.dim.Render(statusText))
		contentLines = append(contentLines, strings.Split(in.MatrixLines, "\n")...)
	}
	if ruleH > 0 {
		contentLines = append(contentLines,
			st.surface.Render(strings.Repeat("─", w)))
	}

	// A fixed-size box, flush to the right edge of the terminal. Width alone only
	// pads — a line longer than w would still push the box wider and drag the
	// whole frame past the screen, so MaxWidth clamps it. Height/MaxHeight pin
	// it to the panel beside it: a taller sidebar makes JoinHorizontal pad the
	// panel with blank rows, which is what left a gap under the prompt.
	//
	// No left border: the main panel's rail already divides the two, and drawing
	// a border here as well put two vertical rules side by side.
	box := lipgloss.NewStyle().
		Width(w).
		MaxWidth(w).
		Background(st.bg)
	if in.Height > 0 {
		box = box.Height(in.Height).MaxHeight(in.Height)
	}

	return box.Render(strings.Join(contentLines, "\n"))
}

// truncateLabel shortens s to at most maxW display cells, marking the cut with
// an ellipsis. Width is measured in cells rather than bytes so wide glyphs and
// multi-byte names cannot overflow the column or be sliced mid-rune.
func truncateLabel(s string, maxW int) string {
	if runewidth.StringWidth(s) <= maxW {
		return s
	}
	return runewidth.Truncate(s, maxW, "…")
}

func sidebarFolderName(workDir string) string {
	if workDir == "" {
		return ""
	}
	return filepath.Base(filepath.Clean(workDir))
}

// formatBytes renders a byte count as "812 B" / "124 KB" / "2.1 MB".
// No GB tier — session artifacts won't hit that scale, and the
// sidebar column is only ~10 chars wide.
func formatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%d KB", n/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

// agentStatusPriority returns a sort key for agent status.
// Running agents appear first, then done, then failed/killed.
func agentStatusPriority(status string) int {
	switch status {
	case "running":
		return 0
	case "done", "completed":
		return 1
	case "failed":
		return 2
	case "killed":
		return 3
	default:
		return 4
	}
}
