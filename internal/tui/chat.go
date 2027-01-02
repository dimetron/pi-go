package tui

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/glamour"
	gansi "github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/x/ansi"

	"charm.land/lipgloss/v2"
)

// wordWrap wraps text to fit within maxWidth columns.
func wordWrap(text string, maxWidth int) []string {
	if maxWidth < 10 || text == "" {
		return []string{text}
	}
	var lines []string
	var current strings.Builder
	for _, r := range text {
		if r == '\n' {
			lines = append(lines, current.String())
			current.Reset()
			continue
		}
		if current.Len() >= maxWidth {
			// Break at word boundary.
			s := current.String()
			lastSpace := strings.LastIndexByte(s, ' ')
			if lastSpace > 0 {
				lines = append(lines, strings.TrimRightFunc(s[:lastSpace], unicode.IsSpace))
				remaining := strings.TrimLeftFunc(s[lastSpace+1:], unicode.IsSpace)
				current.Reset()
				current.WriteString(remaining)
				if r != ' ' {
					current.WriteRune(r)
				}
			} else {
				lines = append(lines, s)
				current.Reset()
				current.WriteRune(r)
			}
		} else {
			current.WriteRune(r)
		}
	}
	if current.Len() > 0 {
		lines = append(lines, current.String())
	}
	return lines
}

// renderWelcome builds the startup welcome screen, constrained to available width.
func (c *ChatModel) renderWelcome(p Palette) string {
	accent := lipgloss.NewStyle().Foreground(p.Primary).Bold(true)
	dim := lipgloss.NewStyle().Foreground(p.Dim)
	cmd := lipgloss.NewStyle().Foreground(p.Cyan)

	// ASCII diagonals, matching the sidebar mascot: ╱ ╲ are East Asian Ambiguous
	// and widen the row in CJK-configured terminals. See face.go.
	face := accent.Render(
		"" +
			`  /\___/\` + "\n" +
			"  ( ◕ ◕ )\n" +
			`   / π \`)

	lines := []string{
		face,
		"",
		accent.Render("  Welcome to pi-go.sh") + dim.Render(" — your AI coding agent"),
		"",
		dim.Render("  Ask me anything or describe a task:"),
		dim.Render("    - ") + dim.Render(`"research this codebase and explain the architecture"`),
		dim.Render("    - ") + dim.Render(`"fix the failing test in auth_test.go"`),
		dim.Render("    - ") + dim.Render(`"add error handling to the upload endpoint"`),
		dim.Render("    - ") + dim.Render(`"explain how the session middleware works"`),
		dim.Render("    - ") + dim.Render(`"refactor this function to use channels"`),
		"",
		dim.Render("  Commands: ") +
			cmd.Render("/help") + dim.Render(" ") +
			cmd.Render("/commit") + dim.Render(" ") +
			cmd.Render("/plan") + dim.Render(" ") +
			cmd.Render("/run") + dim.Render(" ") +
			cmd.Render("/subagents") + dim.Render(" ") +
			cmd.Render("/ping"),
		dim.Render("  Press ") + cmd.Render("Tab") + dim.Render(" to cycle commands, ") +
			cmd.Render("@") + dim.Render(" to mention files"),
	}
	return strings.Join(lines, "\n")
}

// message represents a chat message in the conversation.
type message struct {
	role      string // "user", "assistant", or "tool"
	content   string
	isWarning bool // if true, render with warning style
	isError   bool // if true, render with error style (takes precedence)
	isMeta    bool // if true, render as a dim one-line note (no bullet)
	// isNotice marks a system notice. It renders exactly like a plain reply —
	// a notice is not a warning, so it gets neither the ⚠ bullet nor the
	// warning color — but it is a *closed* block, so streamed text that
	// arrives after it starts a new message instead of overwriting it.
	isNotice bool
	// preRendered marks content that is already terminal output — it carries
	// its own ANSI and must bypass glamour, which treats escape bytes as text
	// and prints them. Used by /theme's palette preview.
	preRendered bool
	tool        string // tool name (for role=="tool")
	toolIn      string // tool input args (for role=="tool")
	// toolID is the provider's function-call ID, carried so an arriving result
	// binds to the card for its own call. A turn routinely issues several calls
	// to the same tool at once (two `read`s, six `edit`s), and matching by name
	// alone hands each result to whichever same-named card is still empty —
	// which is the wrong one. Empty for synthetic cards (grounding) and for any
	// provider that does not populate FunctionCall.ID; see matchToolResultCard.
	toolID string
	// pollCount counts how many calls have folded into this card. A polling
	// tool (bash_wait on a running command) repeats the same call every few
	// seconds by design; each repeat used to append a fresh card, so a command
	// polled fifty times scrolled fifty near-identical blocks past the user.
	// Repeats now refresh the card in place and bump this counter, which the
	// header shows as "×N". Zero for a card that was called once.
	pollCount int
	// pendingRefresh marks a card whose result has been superseded by a newer
	// call that folded into it: the previous output is still on screen, but a
	// fresh result is in flight. It is what lets the card keep showing the last
	// poll's window instead of blanking for the seconds a poll takes, and
	// matchToolResultCard treats it like an empty card when binding the result.
	pendingRefresh bool
	// preview is the thumbnail of the image a read_image call sent to the model.
	preview *imagePreview
	// Subagent event stream (for tool=="agent" or tool=="subagent").
	agentID     string    // subagent ID for matching events
	agentType   string    // subagent type (e.g. "task", "explore")
	agentTitle  string    // short description from prompt
	agentEvents []agentEv // streamed events from the subagent
	// agentLabel is the verbatim string rendered inside "agent[...]" for a
	// card whose label is not derived from agentType. A2A calls set it to the
	// configured agent name (e.g. "istio-agent") so the card reads
	// "agent[istio-agent]" instead of collapsing to "agent[pi]". Empty for
	// subagent cards, which derive the label from agentType.
	agentLabel    string
	pipelineID    string // pipeline ID for grouping
	pipelineMode  string // "single", "parallel", "chain"
	pipelineStep  int    // 1-based step in pipeline
	pipelineTotal int    // total steps in pipeline
	// Render cache: stores pre-rendered output to avoid repeated glamour and
	// chroma work. renderCacheKey fingerprints every input the render depends
	// on, so a message that changes re-renders itself — no caller has to
	// remember to invalidate. See renderKey.
	renderCache    string // cached rendered output
	renderCacheKey uint64 // fingerprint of the inputs that produced renderCache
	renderCached   bool   // whether renderCache holds a valid render
}

// FNV-1a, inlined so fingerprinting a message allocates nothing. hash/fnv would
// return an interface and heap-allocate on every message every frame, which is
// exactly the garbage this cache exists to avoid.
const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

func fnvByte(h uint64, b byte) uint64 {
	h ^= uint64(b)
	return h * fnvPrime64
}

// fnvStr folds s into h, terminated so that ("ab","c") and ("a","bc") differ.
func fnvStr(h uint64, s string) uint64 {
	for i := range len(s) {
		h = fnvByte(h, s[i])
	}
	return fnvByte(h, 0)
}

func fnvInt(h uint64, v int) uint64 {
	u := uint64(v)
	for i := range 8 {
		h = fnvByte(h, byte(u>>(8*i)))
	}
	return h
}

// renderKey fingerprints every input RenderMessages reads to produce this
// message's output: the message's own fields, the terminal width, the tool
// display mode, and the two positional flags that change what is drawn.
//
// This is what makes the cache safe to use mid-turn. The cache used to be
// disabled whenever the agent was running, on the grounds that an earlier
// message could still be mutated — with the result that every frame re-rendered
// (and re-syntax-highlighted) the entire scrollback, several times a second.
// Keying on the inputs gets the same safety without the cost: a mutated message
// simply gets a different key and re-renders.
func (m *message) renderKey(width int, compactTools, hasSeparator, streamingPlaceholder bool, themeKey uint64, blinkOn bool, verbosity ToolVerbosity) uint64 {
	h := fnvOffset64
	h = fnvStr(h, m.role)
	h = fnvStr(h, m.content)
	h = fnvStr(h, m.tool)
	h = fnvStr(h, m.toolIn)
	h = fnvStr(h, m.agentID)
	h = fnvStr(h, m.agentType)
	h = fnvStr(h, m.agentTitle)
	h = fnvStr(h, m.agentLabel)
	h = fnvStr(h, m.pipelineID)
	h = fnvStr(h, m.pipelineMode)
	for _, ev := range m.agentEvents {
		h = fnvStr(h, ev.kind)
		h = fnvStr(h, ev.content)
	}
	h = fnvInt(h, width)
	h = fnvInt(h, m.pipelineStep)
	h = fnvInt(h, m.pipelineTotal)
	h = fnvInt(h, m.pollCount)
	h = fnvInt(h, int(themeKey))
	// The pending-tool bullet blinks on a wall-clock phase; a cached render
	// must not freeze at one phase, so the phase is part of the key. Finished
	// cards render the bullet solid and must not re-render on the phase.
	if blinkOn && m.toolPending() {
		h = fnvByte(h, 1)
	}

	var flags uint16
	if m.isWarning {
		flags |= 1 << 0
	}
	if compactTools {
		flags |= 1 << 1
	}
	if hasSeparator {
		flags |= 1 << 2
	}
	if streamingPlaceholder {
		flags |= 1 << 3
	}
	if m.isError {
		flags |= 1 << 4
	}
	if m.preRendered {
		flags |= 1 << 5
	}
	if m.pendingRefresh {
		flags |= 1 << 6
	}
	if m.isMeta {
		flags |= 1 << 7
	}
	if m.isNotice {
		flags |= 1 << 8
	}
	if m.preview != nil {
		flags |= 1 << 9
	}
	h = fnvInt(h, int(flags))
	// Verbosity changes what a card renders even where CompactTools does not: Smart
	// folds an exploration run and collapses a finished thinking block, Expanded does
	// neither. Without it in the key a mode change replays the previous mode's cached
	// bytes — an alternating-mode test caught exactly that, seeing the render "stay
	// collapsed" in expanded view.
	return fnvInt(h, int(verbosity))
}

// toolPending reports whether a tool card is still waiting on a result, and so
// should draw the blinking bullet rather than the solid one. A card refreshed
// by a repeat call is pending even though it still shows the previous result.
func (m *message) toolPending() bool {
	return m.role == "tool" && (m.content == "" || m.pendingRefresh)
}

// agentEv is a single event from a subagent's event stream.
type agentEv struct {
	kind    string // "tool_call", "tool_result", "text"
	content string
}

// traceEntry represents a single entry in the debug trace log.
type traceEntry struct {
	time    time.Time
	kind    string // "llm", "tool_call", "tool_result", "error"
	summary string // short one-line summary
	detail  string // full content (args, response, etc.)
}

// ChatModel manages the conversation message display, scrolling, and markdown rendering.
type ChatModel struct {
	Messages  []message
	Scroll    int // scroll offset from bottom
	Streaming string
	Thinking  string
	Renderer  *glamour.TermRenderer

	// rendererPaletteKey fingerprints the palette Renderer was built with, so
	// RefreshTheme can tell a real theme change from a redundant call.
	rendererPaletteKey uint64
	TraceLog           []traceEntry
	Width              int
	ToolDisplay        ToolDisplayModel
	// Palette is the resolved theme palette, set each frame by the model before
	// rendering. Zero means the dark default.
	Palette Palette
}

// NewChatModel creates a ChatModel with the given markdown renderer.
func NewChatModel(renderer *glamour.TermRenderer) ChatModel {
	return ChatModel{
		Messages: make([]message, 0),
		Renderer: renderer,
	}
}

// Clear removes all messages and resets scroll.
func (c *ChatModel) Clear() {
	c.Messages = c.Messages[:0]
	c.Scroll = 0
}

// closed reports whether a message is a finished block that must never absorb
// more streamed text. Errors, warnings, meta notes, notices and pre-rendered
// output all carry role "assistant" so they sit in the reply column, but each is
// complete the moment it is appended. Streaming into one overwrites the notice
// with the reply and drags the notice's styling over every line that follows — a
// mid-turn warning used to swallow the rest of the answer and paint it orange.
func (m *message) closed() bool {
	return m.isError || m.isWarning || m.isMeta || m.preRendered || m.isNotice
}

// AppendError adds an error message styled with red text. Errors that end a
// run must be impossible to miss: the plain assistant bubble reads like part of
// the model's answer, which is how provider failures used to slip past.
func (c *ChatModel) AppendError(text string) {
	c.Messages = append(c.Messages, message{
		role:    "assistant",
		content: text,
		isError: true,
	})
	c.closeStreamingBlock()
}

// AppendWarning adds a warning message styled with yellow text.
func (c *ChatModel) AppendWarning(text string) {
	c.Messages = append(c.Messages, message{
		role:      "assistant",
		content:   text,
		isWarning: true,
	})
	c.closeStreamingBlock()
}

// closeStreamingBlock ends the open reply block. The accumulator has to be
// dropped along with it: it holds the text of the block that just closed, and
// the next delta appends to whatever is left in it, so a stale buffer replays
// the previous block inside the new one.
func (c *ChatModel) closeStreamingBlock() {
	c.Streaming = ""
	c.Scroll = 0
}

// AppendNotice adds a system notice to the transcript — a skipped MCP server, a
// blocked skill, an LSP hook warning — styled as an ordinary reply.
//
// It exists rather than reusing AppendWarning because a notice is not a warning:
// "compaction ran" and "update available" carry no ⚠, and dressing them in the
// warning color would make every benign startup message read as a problem.
//
// What it does share with the other appenders is closing the block. A notice
// carries role "assistant" so it sits in the reply column, which means an
// unflagged one is indistinguishable from a reply still being streamed: the next
// text delta appends into it and overwrites the notice before it is ever
// painted. The repaint the notice triggers is not the problem — painting a
// message that the next delta erases is.
func (c *ChatModel) AppendNotice(text string) {
	c.Messages = append(c.Messages, message{
		role:     "assistant",
		content:  text,
		isNotice: true,
	})
	c.closeStreamingBlock()
}

// AppendMeta adds a dim, single-line metadata note to the transcript (e.g. the
// per-turn token summary). It is deliberately low-contrast: it must read as
// chrome around the reply, not as content.
func (c *ChatModel) AppendMeta(text string) {
	c.Messages = append(c.Messages, message{
		role:    "assistant",
		content: text,
		isMeta:  true,
	})
	c.closeStreamingBlock()
}

// ResetScroll resets the scroll offset to bottom.
func (c *ChatModel) ResetScroll() {
	c.Scroll = 0
}

// ScrollUp scrolls up by n lines, clamped to max.
func (c *ChatModel) ScrollUp(n, height int) {
	c.Scroll += n
	maxScroll := c.MaxScroll(height)
	if c.Scroll > maxScroll {
		c.Scroll = maxScroll
	}
}

// ScrollDown scrolls down by n lines, clamped to 0.
func (c *ChatModel) ScrollDown(n int) {
	c.Scroll -= n
	if c.Scroll < 0 {
		c.Scroll = 0
	}
}

// MaxScroll returns the maximum scroll offset for the given terminal height.
func (c *ChatModel) MaxScroll(height int) int {
	if len(c.Messages) == 0 {
		return 0
	}
	messagesView := c.RenderMessages(false)
	totalLines := strings.Count(messagesView, "\n") + 1

	availableHeight := height - 3
	if availableHeight < 1 {
		return 0
	}
	max := totalLines - availableHeight
	if max < 0 {
		return 0
	}
	return max
}

// markdownStyleFor returns the glamour stylesheet for a palette.
//
// The style is chosen from the palette, never probed from the terminal:
// glamour.WithAutoStyle emits an OSC-11 query, and
// TestUpdateRendererDoesNotQueryTerminalBackground exists to keep that out of
// the render path.
//
// It also drops glamour's chroma "Error" background. Both stock stylesheets
// paint unrecognized tokens white-on-red, and chroma's fallback lexer classes
// box-drawing runes (the tree diagrams in our own README) as errors — so an
// untagged fence renders with a column of red bars. Errors fall back to the
// ordinary code foreground instead.
func markdownStyleFor(p Palette) gansi.StyleConfig {
	cfg := styles.DarkStyleConfig
	if p.IsLight {
		cfg = styles.LightStyleConfig
	}
	if p.IsLight {
		// glamour's light stylesheet renders inline code as salmon (ANSI 203)
		// on a light gray, about 3:1 — under the AA floor for body text. The
		// dark stylesheet is left exactly as glamour ships it so dark output is
		// unchanged.
		hex := colorString(p.Mauve)
		bg := colorString(p.Surface0)
		cfg.Code.Color = &hex
		cfg.Code.BackgroundColor = &bg
	}
	if cfg.CodeBlock.Chroma != nil {
		// Copy before mutating: the StyleConfigs are package-level vars in
		// glamour and Chroma is a pointer, so writing through it would corrupt
		// the stylesheet for the whole process.
		chroma := *cfg.CodeBlock.Chroma
		chroma.Error = gansi.StylePrimitive{Color: chroma.Text.Color}
		cfg.CodeBlock.Chroma = &chroma
	}
	return cfg
}

func newMarkdownRenderer(width int, p Palette) (*glamour.TermRenderer, error) {
	return glamour.NewTermRenderer(
		glamour.WithStyles(markdownStyleFor(paletteOrDark(p))),
		glamour.WithWordWrap(width),
		glamour.WithEmoji(),
	)
}

// UpdateRenderer recreates the glamour renderer for the given terminal width.
func (c *ChatModel) UpdateRenderer(width int) {
	c.Width = width
	c.ToolDisplay.Width = width
	if width < 40 {
		width = 40
	}
	c.rendererPaletteKey = paletteKey(paletteOrDark(c.Palette))
	c.Renderer, _ = newMarkdownRenderer(width, c.Palette)
	// Invalidate render caches — width changed so all cached output is stale.
	c.invalidateRenderCaches()
}

// RefreshTheme rebuilds the markdown renderer when the palette has changed
// since the renderer was built, and reports whether it did.
//
// The glamour stylesheet is baked into the TermRenderer, so it is invisible to
// renderKey — a theme switch that only swapped the palette would repaint the
// lipgloss chrome and leave the transcript in the old theme. Callers that
// change the palette (the /theme command, terminal background detection) call
// this to bring the transcript with them.
func (c *ChatModel) RefreshTheme() bool {
	if c.Renderer != nil && c.rendererPaletteKey == paletteKey(paletteOrDark(c.Palette)) {
		return false
	}
	c.UpdateRenderer(c.Width)
	return true
}

// invalidateRenderCaches clears cached rendered output for all messages.
//
// Width and tool-display changes are already covered by renderKey, so this is
// belt-and-braces for anything that changes rendering without touching a keyed
// input — notably the glamour renderer being rebuilt.
func (c *ChatModel) invalidateRenderCaches() {
	for i := range c.Messages {
		c.Messages[i].renderCache = ""
		c.Messages[i].renderCacheKey = 0
		c.Messages[i].renderCached = false
	}
}

// markdownLinkRe matches markdown links with both text and URL.
// Pattern: [text](url) where url starts with file://, http://, or https://
var markdownLinkRe = regexp.MustCompile(`\[([^\]]+)\]\((file://[^)]+|http://[^)]+|https://[^)]+)\)`)
var httpURLRe = regexp.MustCompile(`https?://[^\s<>()\[\]{}"']+`)

const (
	osc8Open  = "\x1b]8;;"
	osc8Close = "\x1b]8;;\x1b\\"
)

// hyperlinkURLs wraps HTTP(S) URLs in OSC 8 hyperlink sequences. Supporting
// terminals open these URLs with their normal click behavior; other terminals
// render the URL text unchanged.
func hyperlinkURLs(text string) string {
	return httpURLRe.ReplaceAllStringFunc(text, func(raw string) string {
		link := strings.TrimRight(raw, ".,;:!?")
		if link == "" {
			return raw
		}
		u, err := url.Parse(link)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return raw
		}
		return osc8Open + link + "\x1b\\" + link + osc8Close + strings.TrimPrefix(raw, link)
	})
}

// hyperlinkRenderedURLs adds OSC 8 hyperlinks to ANSI-styled text. Glamour
// styles URLs with SGR sequences, so each rendered line is processed separately
// with display columns while retaining the original style bytes.
func hyperlinkRenderedURLs(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = hyperlinkRenderedLine(line)
	}
	return strings.Join(lines, "\n")
}

func hyperlinkRenderedLine(line string) string {
	plain := ansi.Strip(line)
	matches := httpURLRe.FindAllStringIndex(plain, -1)
	if len(matches) == 0 {
		return line
	}

	var out strings.Builder
	column := 0
	for _, match := range matches {
		raw := plain[match[0]:match[1]]
		link := strings.TrimRight(raw, ".,;:!?")
		start := lipgloss.Width(plain[:match[0]])
		end := start + lipgloss.Width(link)
		rawEnd := start + lipgloss.Width(raw)

		out.WriteString(ansi.Cut(line, column, start))
		if hyperlinkURLs(link) == link {
			out.WriteString(ansi.Cut(line, start, rawEnd))
		} else {
			out.WriteString(osc8Open)
			out.WriteString(link)
			out.WriteString("\x1b\\")
			out.WriteString(ansi.Cut(line, start, end))
			out.WriteString(osc8Close)
			out.WriteString(ansi.Cut(line, end, rawEnd))
		}
		column = rawEnd
	}
	out.WriteString(ansi.Cut(line, column, lipgloss.Width(plain)))
	return out.String()
}

// expandLinks expands markdown links into inline format when the link text differs from the URL.
// For example: [Link Text](file:///path) becomes "Link Text (/path)"
// But: [https://example.com](https://example.com) stays as-is since text equals URL.
func expandLinks(text string) string {
	return markdownLinkRe.ReplaceAllStringFunc(text, func(match string) string {
		// Extract text and URL from the match.
		parts := markdownLinkRe.FindStringSubmatch(match)
		if len(parts) < 3 {
			return match // safety check, should not happen
		}
		textPart := parts[1]
		urlPart := parts[2]

		// Skip if text equals URL (already expanded/stylized by glamour).
		if textPart == urlPart {
			return match
		}

		// Return inline format: "text (url)" - keep the full URL including file://
		return textPart + " (" + urlPart + ")"
	})
}

// RenderMarkdown renders text as markdown using the glamour renderer.
// It first expands markdown links (like [text](url)) into inline format
// when the link has both a display name and an actual file:// or http:// URL.
//
// Closed ```mermaid fences are drawn as terminal art instead of being printed
// as source. The art is spliced in after glamour has run on the prose around
// it: glamour treats escape bytes as literal text, so anything already
// carrying ANSI has to bypass it.
func (c *ChatModel) RenderMarkdown(text string) string {
	if text == "" {
		return ""
	}
	if c.Renderer == nil {
		return expandLinks(text)
	}

	segments := splitMermaidFences(text)
	if len(segments) == 1 && segments[0].diagram == "" {
		return c.renderMarkdownSegment(text)
	}

	parts := make([]string, 0, len(segments))
	for _, seg := range segments {
		if seg.diagram != "" {
			if art := RenderMermaid(seg.diagram, c.mermaidWidth(), c.Palette); art != "" {
				// Blank lines around the art. Glamour spaces its own blocks
				// apart, but the diagram bypasses glamour precisely because it
				// already carries ANSI — so without this the first row of a
				// box sits directly against the last line of the prose that
				// introduces it, and the two read as one paragraph.
				//
				// Runs of blank lines are collapsed later by
				// collapseBlankLines, so adding one here cannot stack up with
				// the spacing glamour already emitted.
				parts = append(parts, "\n"+art+"\n")
				continue
			}
			// Not a diagram this renderer models, or too wide for the pane:
			// fall through and show the fence as the model wrote it, but with
			// a language Chroma knows so the block does not shimmer on every
			// repaint (see stableFenceLang).
			if rendered := c.renderMarkdownSegment(stableFenceLang(seg.raw)); rendered != "" {
				parts = append(parts, rendered)
			}
			continue
		}
		if rendered := c.renderMarkdownSegment(seg.raw); rendered != "" {
			parts = append(parts, rendered)
		}
	}

	return strings.Join(parts, "\n")
}

// renderMarkdownSegment runs one stretch of markdown through glamour.
func (c *ChatModel) renderMarkdownSegment(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	// Expand markdown links into inline format for better visibility in terminal.
	text = expandLinks(text)
	rendered, err := c.Renderer.Render(text)
	if err != nil {
		return text
	}
	return hyperlinkRenderedURLs(strings.TrimRight(rendered, "\n"))
}

// mermaidWidth is the column budget a diagram has inside an assistant message.
//
// The reserve covers the "◉ " bullet the reply is prefixed with plus glamour's
// own document margin, which the diagram does not get but must not collide
// with. Guessing high here is the safe direction: RenderMermaid rejects
// anything that does not fit, so an over-tight budget costs a diagram, while
// an over-generous one would let art run past the pane edge.
func (c *ChatModel) mermaidWidth() int {
	return renderWrapWidth(c.Width, 6)
}

// PlainTranscript returns the conversation as copy-friendly plain text.
func (c *ChatModel) PlainTranscript() string {
	if len(c.Messages) == 0 {
		return ""
	}

	var b strings.Builder
	for _, msg := range c.Messages {
		content := strings.TrimSpace(msg.content)
		if content == "" {
			continue
		}

		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(transcriptLabel(msg))
		b.WriteString("\n")
		b.WriteString(content)
	}
	return b.String()
}

func transcriptLabel(msg message) string {
	switch msg.role {
	case "user":
		return "User:"
	case "assistant":
		return "Assistant:"
	case "thinking":
		return "Thinking:"
	case "tool":
		if msg.tool != "" {
			return "Tool " + msg.tool + ":"
		}
		return "Tool:"
	default:
		if msg.role == "" {
			return "Message:"
		}
		return msg.role + ":"
	}
}

// RenderMessages renders all messages into a string for display.
func (c *ChatModel) RenderMessages(running bool) string {
	text, _ := c.renderMessages(running)
	return text
}

// renderMessages renders the chat and classifies every line it produces, which
// is what the minimap colors its bars from.
//
// The kinds slice is built in lockstep with the text: each message claims the
// lines it opened, and collapseBlankLines then drops entries from both together,
// so kinds[i] always describes the i-th line of the returned string.
func (c *ChatModel) renderMessages(running bool) (string, []blockKind) {
	text, kinds, _ := c.renderMessagesWithOffsets(running)
	return text, kinds
}

// renderMessagesWithOffsets renders the chat and also reports where each message
// starts, so a jump to "message 12" can be turned into a scroll offset.
//
// offsets has len(Messages)+1 entries: offsets[i] is the first line of message i
// in the returned string, and the final entry is one past the last line. It is
// the last message's end rather than a copy of its start, which is what lets a
// caller compute a height by subtraction without special-casing the tail.
//
// A folded exploration run or a collapsed thinking block still claims every
// message it covers: the run's lines are attributed to the first message of the
// run and the rest map to that same start line. Pointing a later member of the
// group at its own (unrendered) line would scroll the user into the middle of
// the group's single row or past the end.
func (c *ChatModel) renderMessagesWithOffsets(running bool) (string, []blockKind, []int) {
	p := paletteOrDark(c.Palette)
	themeKey := paletteKey(p)

	if len(c.Messages) == 0 {
		welcome := c.renderWelcome(p)
		return welcome, make([]blockKind, strings.Count(welcome, "\n")+1), []int{0}
	}

	dim := lipgloss.NewStyle().Foreground(p.Dim)
	bullet := lipgloss.NewStyle().Foreground(p.Accent).Bold(true).Render("◉ ")
	sepWidth := c.Width
	if sepWidth < 20 {
		sepWidth = 20
	}
	separator := dim.Render(strings.Repeat("─", sepWidth))

	var b strings.Builder
	var kinds []blockKind
	offsets := make([]int, len(c.Messages)+1)
	// Line count emitted so far, kept separately from strings.Count(b.String())
	// because that would make this quadratic over a long conversation.
	lineCount := 0
	lastIdx := len(c.Messages) - 1
	for i := 0; i < len(c.Messages); {
		offsets[i] = lineCount
		msg := &c.Messages[i]

		// A contiguous run of finished, error-free exploration folds into one
		// line in VerbositySmart. Grouping is cross-message, so it lives here in
		// the loop rather than in message.renderKey, which can only see one
		// message. The run stops at anything that is not a completed read-only
		// tool: an edit, a bash call, an error, or a card still waiting on its
		// result, so live progress and mutations are never hidden.
		if run := c.explorationRun(i, running); len(run) > 1 {
			rendered := c.renderExplorationGroup(run, p, dim)
			b.WriteString(rendered)
			// Append to the running slice, not to a fresh one: the kinds recorded for
			// the messages before this group must survive, or the minimap loses its
			// place in the conversation.
			kinds = appendKind(kinds, blockRead, strings.Count(rendered, "\n")+1)
			lineCount += strings.Count(rendered, "\n") + 1
			for j := 1; j < len(run); j++ {
				// Every member of the folded run points at the single row the
				// group rendered, not at a line that does not exist.
				offsets[i+j] = offsets[i]
			}
			i += len(run)
			continue
		}

		isLastAndStreaming := running && i == lastIdx
		key := msg.renderKey(c.Width, c.ToolDisplay.CompactTools, i > 0, isLastAndStreaming, themeKey, c.ToolDisplay.BlinkOn, c.ToolDisplay.Verbosity)
		if msg.renderCached && msg.renderCacheKey == key {
			b.WriteString(msg.renderCache)
			kinds = appendKind(kinds, kindOf(msg), strings.Count(msg.renderCache, "\n"))
			lineCount += strings.Count(msg.renderCache, "\n")
			i++
			continue
		}

		rendered := c.renderMessageBlock(msg, p, bullet, separator, i > 0, isLastAndStreaming)
		b.WriteString(rendered)
		kinds = appendKind(kinds, kindOf(msg), strings.Count(rendered, "\n"))
		lineCount += strings.Count(rendered, "\n")

		// Cache unconditionally: correctness comes from the key, not from
		// guessing which messages are still in flux. The streaming message
		// re-keys on every new token and so re-renders anyway.
		msg.renderCache = rendered
		msg.renderCacheKey = key
		msg.renderCached = true
		i++
	}

	// Subagent blocks, assistant markdown, and tool transitions each emit
	// their own surrounding "\n", and they compound to runs of 2-3 blank
	// lines between blocks — visually noisy when several subagents run in
	//
	// The sentinel is the line count before the collapse. lineCount has been
	// accumulating newlines, and a text of N newlines has N+1 lines, so the
	// one-past-the-end index is lineCount+1 — which is also exactly the last
	// entry collapseBlankLinesMapped emits.
	offsets[len(c.Messages)] = lineCount + 1

	// parallel. Collapse to at most one blank line between content.
	text, kinds, lineMap := collapseBlankLinesMapped(b.String(), kinds)
	// Carry each message start across the collapse with the map, so a jump lands
	// on the message rather than near where it used to be.
	for i := range offsets {
		if offsets[i] >= len(lineMap) {
			offsets[i] = len(lineMap) - 1
		}
		offsets[i] = lineMap[offsets[i]]
	}
	return text, kinds, offsets
}

// renderWrapWidth returns the width available to content indented by reserve
// visible columns, with the floor of 20 every block in renderMessages applies
// so a very narrow pane still wraps rather than collapsing.
func renderWrapWidth(total, reserve int) int {
	if w := total - reserve; w >= 20 {
		return w
	}
	return 20
}

// renderMessageBlock renders one message's contribution to the chat, or "" for
// a role that draws nothing (an unknown role, or an empty thinking/assistant
// message).
func (c *ChatModel) renderMessageBlock(msg *message, p Palette, bullet, separator string, afterFirst, isLastAndStreaming bool) string {
	switch msg.role {
	case "user":
		return c.renderUserBlock(msg.content, p, separator, afterFirst)
	case "tool":
		return "\n" + c.ToolDisplay.RenderToolMessage(*msg)
	case "thinking":
		return c.renderThinkingBlock(msg.content, p)
	case "assistant":
		return c.renderAssistantBlock(msg, p, bullet, isLastAndStreaming)
	}
	return ""
}

// renderUserBlock renders a user turn: the separator that divides it from the
// previous turn, the "> " prompt, and the wrapped prompt text.
func (c *ChatModel) renderUserBlock(content string, p Palette, separator string, afterFirst bool) string {
	var b strings.Builder
	if afterFirst {
		b.WriteString(separator)
		b.WriteString("\n")
	}
	label := lipgloss.NewStyle().
		Foreground(p.Primary).
		Bold(true).
		Render("> ")
	b.WriteString(label)
	for j, line := range wordWrap(content, renderWrapWidth(c.Width, 3)) { // "> " = 3 visible chars
		if j > 0 {
			b.WriteString("\n   ")
		}
		b.WriteString(line)
	}
	b.WriteString("\n")
	return b.String()
}

// maxThinkingLines is how much of a thinking block the chat shows; only the
// most recent lines are kept, to stay compact.
const maxThinkingLines = 6

// collapsedThinkingBody renders a finished thinking block as a single dimmed
// header: "  ▸ Thought · <first heading or 60-char summary> (N lines)".
//
// The content is worth a row in the transcript — it records that the model reasoned,
// and roughly about what — but six lines of finished reasoning per turn is noise
// next to the answer it produced. The summary is the first non-blank line, cut at 60
// columns, so a thinking block that begins with a heading keeps the heading.
func collapsedThinkingBody(content string, p Palette) string {
	lines := strings.Split(content, "\n")
	summary := ""
	for _, line := range lines {
		if s := strings.TrimSpace(line); s != "" {
			summary = truncateRunes(s, 60)
			break
		}
	}
	if summary == "" {
		summary = "(no content)"
	}
	// Count only the lines that carry text; blank separators would inflate the count
	// without adding anything the reader could go back to.
	n := 0
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	dim := lipgloss.NewStyle().Foreground(p.Faint)
	return dim.Render(fmt.Sprintf("  ▸ Thought · %s (%s)", summary, plural(n, "line", "lines")))
}

// renderThinkingBlock renders the 💭 block for the model's reasoning.
func (c *ChatModel) renderThinkingBlock(content string, p Palette) string {
	if content == "" {
		return ""
	}
	// In Smart and Compact, a thinking block the model has moved past collapses to
	// its summary. ChatModel.Thinking being empty is how the agent loop marks the
	// block finished, so a live block still streams its lines.
	if c.ToolDisplay.Verbosity != VerbosityExpanded && c.Thinking == "" {
		return "\n" + collapsedThinkingBody(content, p) + "\n"
	}
	thinkStyle := lipgloss.NewStyle().Foreground(p.Faint).Italic(true)
	thinkBullet := lipgloss.NewStyle().Foreground(p.Faint).Render("💭 ")

	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(thinkBullet)
	// Show last few lines of thinking to keep it compact.
	lines := strings.Split(content, "\n")
	if len(lines) > maxThinkingLines {
		lines = lines[len(lines)-maxThinkingLines:]
	}
	// Content width accounting for the bullet prefix.
	contentWidth := renderWrapWidth(c.Width, 3) // "💭 " = 3 visible chars
	for j, line := range lines {
		if j > 0 {
			b.WriteString("   ")
		}
		// Wrap each line to fit available width.
		for k, wl := range wordWrap(line, contentWidth) {
			if k > 0 {
				b.WriteString("\n")
			}
			b.WriteString(thinkStyle.Render(wl))
		}
		if j < len(lines)-1 {
			b.WriteString("\n")
		}
	}
	b.WriteString("\n")
	return b.String()
}

// renderAssistantBlock renders an assistant turn, or "" when there is nothing
// to show. A streaming turn with no content yet renders as "..." so the reply
// has somewhere to appear.
func (c *ChatModel) renderAssistantBlock(msg *message, p Palette, bullet string, isLastAndStreaming bool) string {
	content := msg.content
	if content == "" && isLastAndStreaming {
		content = "..."
	}
	if content == "" {
		return ""
	}
	return "\n" + c.assistantBody(msg, content, p, bullet) + "\n"
}

// assistantBody renders the assistant content itself, styled by which kind of
// message it is. Only one of these applies, and the order is the precedence
// they have always had: error, then warning, then meta, then the reply.
func (c *ChatModel) assistantBody(msg *message, content string, p Palette, bullet string) string {
	switch {
	case msg.isError:
		return c.assistantErrorBody(content, p)
	case msg.isWarning:
		// Peach, not Warning: the warning role is a yellow, and yellow is the
		// classic light-theme casualty — it washes out to nothing on white.
		// Orange carries the same "look here, but nothing broke" weight and
		// stays legible on both backgrounds.
		return c.assistantWarningBody(content, p)
	case msg.isMeta:
		// A dim "Σ" prefix marks the line as a per-turn tally rather than the
		// model's own words — the reply uses "◉", so the two must never be
		// confusable.
		metaStyle := lipgloss.NewStyle().Foreground(p.Dim)
		return metaStyle.Render("Σ " + content)
	case msg.preRendered:
		return bullet + content
	default:
		return bullet + c.RenderMarkdown(content)
	}
}

// assistantErrorBody renders an error reply. Provider errors carry the raw JSON
// body, which is far wider than the pane. Wrap it like the user/thinking blocks
// do — an error truncated by the terminal is barely better than the silent
// failure this replaces.
func (c *ChatModel) assistantErrorBody(content string, p Palette) string {
	return c.noticeBody(content, "✖ ", lipgloss.NewStyle().Foreground(p.Error).Bold(true))
}

// assistantWarningBody renders a warning reply, wrapped for the same reason
// errors are. A retry notice or a loop-detection line easily outruns the pane,
// and an over-wide line is cut at the right edge by the terminal — which takes
// the trailing SGR reset with it and leaves the styling open, so everything
// drawn afterwards inherits the warning's orange.
func (c *ChatModel) assistantWarningBody(content string, p Palette) string {
	return c.noticeBody(content, "⚠ ", lipgloss.NewStyle().Foreground(p.Peach).Bold(true))
}

// noticeBody renders a bullet-prefixed notice wrapped to the pane, styling and
// closing each line on its own so no line can carry an unterminated color into
// the next one. The hanging indent keeps continuation lines under the text
// rather than under the bullet.
func (c *ChatModel) noticeBody(content, bullet string, style lipgloss.Style) string {
	var b strings.Builder
	b.WriteString(style.Render(bullet))
	contentWidth := renderWrapWidth(c.Width, 3) // bullet plus the hanging indent
	for j, line := range wordWrap(content, contentWidth) {
		if j > 0 {
			b.WriteString("\n   ")
		}
		b.WriteString(style.Render(line))
	}
	return b.String()
}

// appendKind records that a message opened n lines of output.
func appendKind(kinds []blockKind, kind blockKind, n int) []blockKind {
	for range n {
		kinds = append(kinds, kind)
	}
	return kinds
}

// collapseBlankLines replaces every run of two or more blank/whitespace-only
// lines with a single empty line, preserving all non-blank content verbatim
// (including its leading whitespace, gutter prefixes, and ANSI styling). The
// final trailing newline state is also preserved.
//
// kinds is filtered alongside the lines so the two stay index-aligned: a line
// that survives keeps its kind, and a dropped blank line drops its kind too.
// A nil or short kinds is padded, so callers that only want the text can pass
// nil and ignore the second result.
func collapseBlankLines(s string, kinds []blockKind) (string, []blockKind) {
	text, k, _ := collapseBlankLinesMapped(s, kinds)
	return text, k
}

// collapseBlankLinesMapped is collapseBlankLines plus the line mapping callers
// need to address a line by its pre-collapse index.
//
// lineMap has len(lines)+1 entries: lineMap[i] is where pre-collapse line i
// landed. Entries for dropped lines point at the line that replaced them, and
// the final entry is len(out), so a caller that holds an offset into the
// uncollapsed text can carry it across exactly rather than by guessing how many
// lines went away.
func collapseBlankLinesMapped(s string, kinds []blockKind) (string, []blockKind, []int) {
	if s == "" {
		return s, nil, []int{0}
	}
	lines := strings.Split(s, "\n")

	// Each message contributes as many kinds as it opened lines; the final line
	// after the last newline belongs to no message, hence the padding.
	for len(kinds) < len(lines) {
		kinds = append(kinds, blockNone)
	}

	out := make([]string, 0, len(lines))
	outKinds := make([]blockKind, 0, len(lines))
	lineMap := make([]int, len(lines)+1)
	prevBlank := false
	for i, line := range lines {
		if blankFast(line) {
			if prevBlank {
				// Dropped: it addresses the previous surviving line, so a jump to
				// a collapsed blank line lands on the content just above it.
				lineMap[i] = len(out) - 1
				if lineMap[i] < 0 {
					lineMap[i] = 0
				}
				continue
			}
			prevBlank = true
			lineMap[i] = len(out)
			out = append(out, "")
			outKinds = append(outKinds, blockNone)
			continue
		}
		prevBlank = false
		lineMap[i] = len(out)
		out = append(out, line)
		outKinds = append(outKinds, kinds[i])
	}
	lineMap[len(lines)] = len(out)
	return strings.Join(out, "\n"), outKinds, lineMap
}

// countByRole counts messages with the given role.
func countByRole(msgs []message, role string) int {
	n := 0
	for _, msg := range msgs {
		if msg.role == role {
			n++
		}
	}
	return n
}

// formatTokenCount formats a token count with K/M suffixes.
func formatTokenCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// explorationRun returns the contiguous run of foldable exploration messages
// starting at i, or nil when the run is not worth folding.
//
// A message is foldable when it is a completed, error-free tool whose block kind is
// blockRead. Completion is msg.toolPending() == false rather than a `done` field,
// which does not exist; error-freedom is isFailedToolResult on the result body,
// because the chat model does not carry a separate error flag for tool cards.
//
// The run stops at the first message that is not foldable, so an edit, a bash call,
// a failure or a pending card always ends the fold and renders in full.
func (c *ChatModel) explorationRun(i int, running bool) []int {
	if c.ToolDisplay.Verbosity != VerbositySmart {
		return nil
	}
	var run []int
	lastIdx := len(c.Messages) - 1
	for j := i; j < len(c.Messages); j++ {
		msg := &c.Messages[j]
		if !c.foldableExploration(msg, j == lastIdx && running) {
			break
		}
		run = append(run, j)
	}
	if len(run) < 2 {
		// A single card is cheaper to read in full than as a summary plus a count.
		return nil
	}
	return run
}

// foldableExploration reports whether one message is a completed, error-free
// read-only tool card.
func (c *ChatModel) foldableExploration(msg *message, isLastAndStreaming bool) bool {
	if msg.role != "tool" || msg.tool == "" {
		return false
	}
	// A card still waiting on its result is live progress; folding it would hide
	// the only sign that the agent is doing something.
	if msg.toolPending() || (isLastAndStreaming && msg.content == "") {
		return false
	}
	if msg.isError || isFailedToolResult(msg.content) {
		return false
	}
	return toolBlockKind(msg.tool) == blockRead
}

// renderExplorationGroup renders a folded run as one summary line plus its rail
// kinds.
//
// The rail kinds matter: the minimap is built from the per-line classification of
// the whole transcript, so a group that replaced N cards must still contribute N
// cards' worth of blockRead lines. Otherwise the strip would shrink and the thumb
// would point at a different place in the conversation than it did a frame ago.
func (c *ChatModel) renderExplorationGroup(run []int, p Palette, dim lipgloss.Style) string {
	reads, searches, others := 0, 0, 0
	for _, idx := range run {
		switch c.Messages[idx].tool {
		case "read":
			reads++
		case "grep", "ripgrep":
			searches++
		default: // find, ls, tree, glob
			others++
		}
	}

	var parts []string
	if reads > 0 {
		parts = append(parts, plural(reads, "read", "reads"))
	}
	if searches > 0 {
		parts = append(parts, plural(searches, "search", "searches"))
	}
	if others > 0 {
		parts = append(parts, fmt.Sprintf("%d listed", others))
	}
	summary := strings.Join(parts, ", ")

	line := "\n" + dim.Render("  ▸ Explored · "+summary+"  ") +
		dim.Render("(ctrl+o to expand)")
	return line
}

// plural renders n with the singular or plural noun.
func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
